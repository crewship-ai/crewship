package work

import (
	"context"
	"errors"
	"testing"
)

func crashDelivery(sourceID string) Delivery {
	return Delivery{
		WorkspaceID: "ws1", EndpointID: "ep1", EndpointKind: "routine",
		Profile: "standard-webhooks", SourceDeliveryID: sourceID,
		BodySHA256: "sha-of-the-body", BodyBytes: 12,
		RawBody: []byte(`{"n":1}`), FilterDecision: FilterAccepted,
	}
}

func crashWork() AcceptRequest {
	return AcceptRequest{
		WorkspaceID: "ws1", Source: SourceWebhook, Class: ClassBackground,
		AgentID: "agent-jamie",
	}
}

// §5's delivery table, in one test: a duplicate returns the original receipt, the
// same id with a different body is a conflict, and an ignored delivery is
// recorded without producing work.
func TestAcceptDelivery_DuplicateConflictAndIgnored(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := context.Background()

	accept := func(d Delivery, w AcceptRequest) (Receipt, error) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return Receipt{}, err
		}
		r, err := s.AcceptDeliveryTx(ctx, tx, d, w)
		if err != nil {
			_ = tx.Rollback()
			return Receipt{}, err
		}
		return r, tx.Commit()
	}

	first, err := accept(crashDelivery("dlv-1"), crashWork())
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if first.Duplicate || first.WorkID == "" {
		t.Fatalf("first = %+v, want a fresh acceptance with a work id", first)
	}

	again, err := accept(crashDelivery("dlv-1"), crashWork())
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	if !again.Duplicate || again.WorkID != first.WorkID || again.DeliveryID != first.DeliveryID {
		t.Errorf("duplicate = %+v, want the original ids with Duplicate set", again)
	}

	changed := crashDelivery("dlv-1")
	changed.BodySHA256 = "a-different-body"
	if _, err := accept(changed, crashWork()); !errors.Is(err, ErrDeliveryConflict) {
		t.Errorf("same id, different body = %v, want ErrDeliveryConflict", err)
	}

	ignored := crashDelivery("dlv-ping")
	ignored.FilterDecision = FilterIgnored
	ignored.FilterReason = "ping"
	ignored.EventType = "ping"
	r, err := accept(ignored, crashWork())
	if err != nil {
		t.Fatalf("ignored: %v", err)
	}
	if r.WorkID != "" {
		t.Errorf("an ignored delivery produced work %q; a ping must not wake an agent", r.WorkID)
	}
	if r.DeliveryID == "" {
		t.Error("an ignored delivery was not recorded; the filter decision has to stay auditable")
	}
	var items int
	if err := db.QueryRow(`SELECT COUNT(*) FROM work_items`).Scan(&items); err != nil {
		t.Fatalf("count: %v", err)
	}
	if items != 1 {
		t.Errorf("work items = %d, want 1 (only the accepted delivery produced any)", items)
	}
}

// GitHub does not sign its delivery id, so the same verified bytes arriving under
// a fresh id are the same delivery. §5 accepts that this merges two genuinely
// distinct deliveries whose payloads are byte-identical; it is a deliberate
// trade, and this pins that it happens on purpose.
func TestAcceptDelivery_ContentKeySuppressesAReplayUnderAFreshID(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := context.Background()

	accept := func(d Delivery) (Receipt, error) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return Receipt{}, err
		}
		r, err := s.AcceptDeliveryTx(ctx, tx, d, crashWork())
		if err != nil {
			_ = tx.Rollback()
			return Receipt{}, err
		}
		return r, tx.Commit()
	}

	gh := func(deliveryID string) Delivery {
		d := crashDelivery(deliveryID)
		d.Profile = "github"
		d.ContentKey = "sha256:identical-verified-bytes"
		return d
	}

	first, err := accept(gh("gh-delivery-1"))
	if err != nil {
		t.Fatalf("first: %v", err)
	}

	replay, err := accept(gh("gh-delivery-2"))
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replay.Duplicate || replay.WorkID != first.WorkID {
		t.Errorf("replay under a fresh delivery id = %+v, want the original work %q",
			replay, first.WorkID)
	}

	// Different bytes are a different delivery, even on the same endpoint.
	other := gh("gh-delivery-3")
	other.ContentKey = "sha256:different-verified-bytes"
	other.BodySHA256 = "another-body"
	fresh, err := accept(other)
	if err != nil {
		t.Fatalf("distinct payload: %v", err)
	}
	if fresh.Duplicate || fresh.WorkID == first.WorkID {
		t.Errorf("a distinct payload was merged into %q", first.WorkID)
	}
}

// Concurrent duplicates: the provider retried while the first was still in
// flight. Exactly one work item, one stable receipt, no errors.
func TestAcceptDelivery_ConcurrentDuplicatesCollapseToOne(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := context.Background()

	const n = 24
	type result struct {
		receipt Receipt
		err     error
	}
	results := make([]result, n)
	start := make(chan struct{})
	done := make(chan int, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			<-start
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				results[i] = result{err: err}
				done <- i
				return
			}
			r, err := s.AcceptDeliveryTx(ctx, tx, crashDelivery("dlv-concurrent"), crashWork())
			if err != nil {
				_ = tx.Rollback()
				results[i] = result{err: err}
				done <- i
				return
			}
			results[i] = result{receipt: r, err: tx.Commit()}
			done <- i
		}(i)
	}
	close(start)
	for i := 0; i < n; i++ {
		<-done
	}

	seen := map[string]int{}
	var fresh, errs int
	for _, r := range results {
		if r.err != nil {
			errs++
			t.Logf("accept error: %v", r.err)
			continue
		}
		seen[r.receipt.WorkID]++
		if !r.receipt.Duplicate {
			fresh++
		}
	}
	if errs != 0 {
		t.Errorf("%d of %d concurrent duplicates errored", errs, n)
	}
	if len(seen) != 1 {
		t.Errorf("distinct receipts = %d, want 1", len(seen))
	}
	if fresh != 1 {
		t.Errorf("%d acceptances reported themselves as fresh, want exactly 1", fresh)
	}
	var items, deliveries int
	if err := db.QueryRow(`SELECT COUNT(*) FROM work_items`).Scan(&items); err != nil {
		t.Fatalf("count work: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM webhook_deliveries`).Scan(&deliveries); err != nil {
		t.Fatalf("count deliveries: %v", err)
	}
	if items != 1 || deliveries != 1 {
		t.Errorf("%d work items and %d deliveries, want 1 and 1", items, deliveries)
	}
}
