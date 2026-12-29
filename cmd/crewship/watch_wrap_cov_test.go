package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func newWatchTestCmd() *cobra.Command {
	c := &cobra.Command{Use: "watchtest"}
	addWatchFlag(c)
	return c
}

func TestWatchWrap_PassthroughWhenFlagEmpty(t *testing.T) {
	c := newWatchTestCmd()

	var calls int
	sentinel := errors.New("inner sentinel")
	wrapped := watchWrap(func(cmd *cobra.Command, args []string) error {
		calls++
		if cmd != c {
			t.Errorf("inner received wrong cmd: %v", cmd)
		}
		if len(args) != 1 || args[0] != "arg1" {
			t.Errorf("inner args: got %v", args)
		}
		return sentinel
	})

	err := wrapped(c, []string{"arg1"})
	if !errors.Is(err, sentinel) {
		t.Errorf("got %v; want inner error passed through", err)
	}
	if calls != 1 {
		t.Errorf("inner called %d times, want 1", calls)
	}
}

func TestWatchWrap_InvalidDuration(t *testing.T) {
	c := newWatchTestCmd()
	if err := c.Flags().Set("watch", "banana"); err != nil {
		t.Fatal(err)
	}

	var calls int
	wrapped := watchWrap(func(*cobra.Command, []string) error {
		calls++
		return nil
	})
	err := wrapped(c, nil)
	if err == nil || !strings.Contains(err.Error(), "--watch") {
		t.Errorf("got %v; want --watch parse error", err)
	}
	if calls != 0 {
		t.Errorf("inner must not run on a bad duration; ran %d times", calls)
	}
}
