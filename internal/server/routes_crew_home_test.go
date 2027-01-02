package server

import (
	"testing"
	"time"
)

func TestParseCrewHomeFolders(t *testing.T) {
	output := "3\t12\t/home/agent/.local/state/test\x00" +
		"4\t13\t/home/agent/.config/tab\tand\nnewline\x00" +
		"5\t14\t/home/agent/.cache/rebuilt\x00" +
		"6\t15\t/home/agent/.cache\x00" +
		"15\t15\t/home/agent\x00"

	folders, err := parseCrewHomeFolders(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 3 {
		t.Fatalf("got %d folders, want 3", len(folders))
	}
	if !folders[0].BackupExcluded || folders[0].Path != ".cache" {
		t.Errorf("cache entry = %+v", folders[0])
	}
	if folders[1].Path != ".config/tab\tand\nnewline" {
		t.Errorf("config entry = %+v", folders[1])
	}
	state := folders[2]
	if state.Path != ".local/state/test" || state.BackupExcluded || state.SizeBytes != 3 || !state.ModifiedAt.Equal(time.Unix(12, 0)) {
		t.Errorf("state entry = %+v", state)
	}
	if _, err := parseCrewHomeFolders("15\t15\t/home/agent/.cache\x00"); err == nil {
		t.Error("accepted a listing missing the final root entry")
	}
}
