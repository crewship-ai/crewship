//go:build windows

package main

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestSeedAuthFileDescriptor(t *testing.T) {
	const owner = "S-1-5-21-1-2-3-1001"
	const allowed = "(A;;FR;;;" + owner + ")(A;;FR;;;SY)(A;;FR;;;BA)"
	for _, tc := range []struct {
		name, acl string
		want      bool
	}{
		{"missing DACL", "", false},
		{"trusted readers", "D:" + allowed, true},
		{"deny before trusted readers", "D:(D;;FR;;;BU)" + allowed, true},
		{"untrusted reader after trusted entries", "D:" + allowed + "(A;;FR;;;WD)", false},
		{"untrusted change permissions", "D:(A;;WD;;;BU)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString("O:" + owner + tc.acl)
			if err != nil {
				t.Fatal(err)
			}
			if got := authFileDescriptorOK(sd); got != tc.want {
				t.Fatalf("authFileDescriptorOK = %v, want %v", got, tc.want)
			}
		})
	}
}
