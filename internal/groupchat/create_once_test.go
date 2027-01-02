package groupchat

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// A person whose connection dropped sends the creation again: one room.
func TestCreateOnce_RepeatOpensTheSameRoom(t *testing.T) {
	s, _, _ := fixture(t)
	ctx := context.Background()
	in := CreateInput{Title: "Launch", Kind: "group", MemberIDs: []string{"u1"}, ClientID: "key-1"}
	var wg sync.WaitGroup
	ids := make([]string, 4)
	created := make([]bool, 4)
	for i := range ids {
		wg.Go(func() {
			c, made, err := s.CreateOnce(ctx, "w", "u0", in)
			if err != nil {
				t.Error(err)
			}
			ids[i], created[i] = c.ID, made
		})
	}
	wg.Wait()
	n := 0
	for i, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("rooms %v", ids)
		}
		if created[i] {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d requests report making the room", n)
	}
	rooms, err := s.List(ctx, "w", "u0", 50)
	if err != nil || len(rooms) != 1 {
		t.Fatalf("rooms = %d, %v", len(rooms), err)
	}

	// Another title still opens it, and so does the same people in another
	// order or named twice.
	in.Title, in.MemberIDs = "Launch 2", []string{"u1", "u0", "u1"}
	if c, made, err := s.CreateOnce(ctx, "w", "u0", in); err != nil || made || c.ID != ids[0] || c.Title != "Launch" {
		t.Fatalf("same people again: %+v %v %v", c, made, err)
	}
	in.Kind = "channel"
	for _, visibility := range []string{"public", "private"} {
		in.Visibility = visibility
		if _, _, err := s.CreateOnce(ctx, "w", "u0", in); !errors.Is(err, ErrConflict) {
			t.Fatalf("same key for a %s channel: %v", visibility, err)
		}
	}
	// The key belongs to one person, and no key means a new room every time.
	in = CreateInput{Title: "Launch", Kind: "group", MemberIDs: []string{"u0"}, ClientID: "key-1"}
	if c, made, err := s.CreateOnce(ctx, "w", "u1", in); err != nil || !made || c.ID == ids[0] {
		t.Fatalf("another person's room: %+v %v %v", c, made, err)
	}
	in.ClientID = ""
	a, err := s.Create(ctx, "w", "u0", in)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := s.Create(ctx, "w", "u0", in); err != nil || a.ID == b.ID {
		t.Fatalf("rooms without a key: %v %v", b.ID, err)
	}
}

// The people are part of what the key names, also after a room's members
// changed: the chat that was chosen is the one that is created.
func TestCreateOnce_OtherPeopleGetTheirOwnRoom(t *testing.T) {
	s, _, _ := fixture(t)
	ctx := context.Background()
	for _, kind := range []string{"group", "channel"} {
		in := CreateInput{Title: "Launch", Kind: kind, MemberIDs: []string{"u1"}, ClientID: "key-" + kind}
		if kind == "channel" {
			in.Visibility = "private"
		}
		first, _, err := s.CreateOnce(ctx, "w", "u0", in)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM workspace_conversation_members WHERE conversation_id=? AND user_id='u1'`, first.ID); err != nil {
			t.Fatal(err)
		}
		again, made, err := s.CreateOnce(ctx, "w", "u0", in)
		if err != nil || made || again.ID != first.ID {
			t.Fatalf("%s: repeat after a member left: %+v %v %v", kind, again, made, err)
		}
		in.MemberIDs = nil
		other, made, err := s.CreateOnce(ctx, "w", "u0", in)
		if err != nil || !made || other.ID == first.ID {
			t.Fatalf("%s: other people: %+v %v %v", kind, other, made, err)
		}
	}
}
