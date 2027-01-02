package groupchat

import (
	"context"
	"errors"
	"testing"
)

// N4: a private channel is seen, listed and read only by its members; the
// creator adds and removes them; a removed member loses access; no agents.
func TestPrivateChannel_MembersOnly(t *testing.T) {
	s, db, _ := fixture(t)
	ctx := context.Background()
	c, err := s.Create(ctx, "w", "u0", CreateInput{Title: "Leads", Kind: "channel", Visibility: "private", MemberIDs: []string{"u1"}})
	if err != nil {
		t.Fatal(err)
	}
	if c.Visibility != "private" || c.AccessScope != "participants" {
		t.Fatalf("created %+v", c)
	}
	if _, _, err := s.Send(ctx, "w", "u1", c.ID, SendInput{ClientID: "m1", Content: "members only"}); err != nil {
		t.Fatal(err)
	}

	listed := func(u string) bool {
		rows, err := s.List(ctx, "w", u, 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.ID == c.ID {
				return true
			}
		}
		return false
	}
	if _, err := s.Get(ctx, "w", "u2", c.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-member get: %v", err)
	}
	if _, err := s.Messages(ctx, "w", "u2", c.ID, 0, 50); err == nil {
		if msgs, _ := s.Messages(ctx, "w", "u2", c.ID, 0, 50); len(msgs) != 0 {
			t.Fatalf("non-member read messages: %v", msgs)
		}
	}
	if _, _, err := s.Send(ctx, "w", "u2", c.ID, SendInput{ClientID: "x", Content: "hi"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-member send: %v", err)
	}
	if listed("u2") || !listed("u1") {
		t.Fatal("listing does not follow membership")
	}
	if err := s.MarkRead(ctx, "w", "u2", c.ID, 1); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-member mark read: %v", err)
	}

	// Only the creator adds; the added member reads the history.
	if err := s.AddMember(ctx, "w", "u1", c.ID, "u2"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("member added someone: %v", err)
	}
	if err := s.AddMember(ctx, "w", "u0", c.ID, "u2"); err != nil {
		t.Fatal(err)
	}
	if msgs, err := s.Messages(ctx, "w", "u2", c.ID, 0, 50); err != nil || len(msgs) != 1 {
		t.Fatalf("added member history %v %v", msgs, err)
	}

	// Removal keeps the read cursor row (channel semantics) but ends access.
	if err := s.MarkRead(ctx, "w", "u2", c.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveMember(ctx, "w", "u0", c.ID, "u2"); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_conversation_members WHERE conversation_id=? AND user_id='u2'`, c.ID).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("cursor row %d %v", rows, err)
	}
	if _, err := s.Get(ctx, "w", "u2", c.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("removed member still reads: %v", err)
	}
	if listed("u2") {
		t.Fatal("removed member still lists the channel")
	}

	// No agents in a private channel.
	if _, err := db.Exec(`INSERT INTO agents(id,workspace_id,name) VALUES('pa','w','Agent')`); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAgent(ctx, "w", "u0", c.ID, "pa"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("agent joined a private channel: %v", err)
	}
}

// A channel without visibility stays public, as before; a group takes none.
func TestChannelVisibility_DefaultsAndValidation(t *testing.T) {
	s, _, _ := fixture(t)
	ctx := context.Background()
	c := create(t, s, "channel")
	if c.Visibility != "public" || c.AccessScope != "workspace" {
		t.Fatalf("default channel %+v", c)
	}
	if got, err := s.Get(ctx, "w", "u7", c.ID); err != nil || got.Visibility != "public" {
		t.Fatalf("public channel read by any member: %+v %v", got, err)
	}
	for _, in := range []CreateInput{
		{Title: "x", Kind: "group", Visibility: "private", MemberIDs: []string{"u1"}},
		{Title: "x", Kind: "channel", Visibility: "secret"},
	} {
		if _, err := s.Create(ctx, "w", "u0", in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v accepted: %v", in, err)
		}
	}
}
