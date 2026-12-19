package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWorkbookBinaryFraming(t *testing.T) {
	w := httptest.NewRecorder()
	file := []byte("PK\x00\xff")
	writeWorkbookBinary(w, struct{}{}, file)
	if w.Header().Get("Content-Type") != workbookBinary || binary.BigEndian.Uint32(w.Body.Next(4)) != 2 || string(w.Body.Next(2)) != "{}" || !bytes.Equal(w.Body.Bytes(), file) {
		t.Fatal("invalid binary frame")
	}
	for _, raw := range []string{"null", `{"bytes":null}`, `{"BYTES":"AA=="}`, `{"unknown":true}`, "{}{}"} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("X-Craft-Metadata", base64.RawURLEncoding.EncodeToString([]byte(raw)))
		if decodeWorkbookMetadata(r, &craftNativeSnapshotBody{}) == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	for _, length := range []int64{-1, 4, 5} {
		for _, limit := range []int64{3, 4} {
			r := httptest.NewRequest("POST", "/", bytes.NewReader(file))
			r.ContentLength = length
			w := httptest.NewRecorder()
			b, ok := readWorkbookBody(w, r, limit)
			if ok != (limit == 4 && length != 5) || ok && !bytes.Equal(b, file) || !ok && w.Code != 413 {
				t.Fatalf("length %d limit %d status %d", length, limit, w.Code)
			}
		}
	}
}

type workbookDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *workbookDeadlineRecorder) SetReadDeadline(end time.Time) error {
	w.deadline = end
	return nil
}

func TestWorkbookBodyDeadline(t *testing.T) {
	for _, duration := range []time.Duration{time.Minute, 15 * time.Minute} {
		ctx, cancel := context.WithTimeout(t.Context(), duration)
		r := httptest.NewRequest("POST", "/", bytes.NewReader([]byte("book"))).WithContext(ctx)
		w := &workbookDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		start := time.Now()
		_, ok := readWorkbookBody(w, r, 4)
		end, _ := ctx.Deadline()
		cancel()
		if !ok || w.deadline.After(end) || w.deadline.After(time.Now().Add(uploadIdleWindow)) || w.deadline.Before(start.Add(uploadIdleWindow)) && !w.deadline.Equal(end) {
			t.Fatalf("window %s: deadline %v, reservation %v", duration, w.deadline, end)
		}
	}
}
