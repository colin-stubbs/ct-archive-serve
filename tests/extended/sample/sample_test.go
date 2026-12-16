package sample

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the committed sample archive part")

// committedPart is the sample part that compose-test.yml uploads to Garage.
var committedPart = filepath.Join("..", "sample-archive", Folder, "000.zip")

// TestCommittedPartIsCurrent keeps the committed sample part in step with
// Build, which the extended tests use for the expected bytes. Regenerate it
// with: go test ./tests/extended/sample -update
func TestCommittedPartIsCurrent(t *testing.T) {
	t.Parallel()
	want, err := Build()
	if err != nil {
		t.Fatal(err)
	}
	again, err := Build()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, again) {
		t.Fatal("Build() is not deterministic")
	}
	if *update {
		if mkErr := os.MkdirAll(filepath.Dir(committedPart), 0o750); mkErr != nil {
			t.Fatal(mkErr)
		}
		if wErr := os.WriteFile(committedPart, want, 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	}
	got, err := os.ReadFile(committedPart)
	if err != nil {
		t.Fatalf("%v (regenerate with: go test ./tests/extended/sample -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is out of date (regenerate with: go test ./tests/extended/sample -update)", committedPart)
	}
}
