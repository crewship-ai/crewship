package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeliverCommandPostsTheFileToTheSidecar(t *testing.T) {
	var gotPath, gotDest, gotContent string
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
		}
		gotDest = r.FormValue("path")
		f, _, err := r.FormFile("file")
		if err == nil {
			raw, _ := io.ReadAll(f)
			gotContent = string(raw)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"crew_id":"c1","path":"reports/r.txt","size":5}`))
	}))
	defer sidecar.Close()
	src := filepath.Join(t.TempDir(), "r.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := newDeliverCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{src, "--crew", "beta", "--as", "reports/r.txt", "--sidecar", sidecar.URL})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if gotPath != "POST /connections/beta/files" || gotDest != "reports/r.txt" || gotContent != "hello" {
		t.Fatalf("request = %q dest=%q content=%q", gotPath, gotDest, gotContent)
	}
}

func TestDeliverCommandShowsTheRefusal(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"The link from Alpha to Beta allows work only"}`))
	}))
	defer sidecar.Close()
	src := filepath.Join(t.TempDir(), "r.txt")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := newDeliverCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{src, "--crew", "beta", "--sidecar", sidecar.URL})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "allows work only") {
		t.Fatalf("err = %v, want the server's reason", err)
	}
}

func TestDeliverCommandRefusesBadInput(t *testing.T) {
	src := filepath.Join(t.TempDir(), "r.txt")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{src},
		{src, "--crew", "a/b"},
		{src, "--crew", "beta", "--sidecar", "http://example.com:9119"},
		{filepath.Dir(src), "--crew", "beta"},
		{src + ".missing", "--crew", "beta"},
	} {
		cmd := newDeliverCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("args %v: want an error", args)
		}
	}
}
