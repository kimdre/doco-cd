package git

import (
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"
)

func TestDiffFileFromChangeEntryKeepsGitlinks(t *testing.T) {
	t.Parallel()

	hash := plumbing.NewHash("1111111111111111111111111111111111111111")

	entry := object.ChangeEntry{
		Name: "dependency",
		TreeEntry: object.TreeEntry{
			Name: "dependency",
			Mode: filemode.Submodule,
			Hash: hash,
		},
	}

	got := diffFileFromChangeEntry(entry)
	if got == nil {
		t.Fatal("diffFileFromChangeEntry() = nil, want a file for the gitlink")
	}

	if got.Mode() != filemode.Submodule {
		t.Errorf("Mode() = %v, want %v", got.Mode(), filemode.Submodule)
	}

	if got.Path() != "dependency" {
		t.Errorf("Path() = %q, want %q", got.Path(), "dependency")
	}

	if got.Hash() != hash {
		t.Errorf("Hash() = %s, want %s", got.Hash(), hash)
	}
}

func TestDiffFileFromChangeEntryIgnoresNonFiles(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		entry object.ChangeEntry
	}{
		{
			name: "directory",
			entry: object.ChangeEntry{
				Name:      "dir",
				TreeEntry: object.TreeEntry{Name: "dir", Mode: filemode.Dir},
			},
		},
		{
			name:  "empty entry",
			entry: object.ChangeEntry{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := diffFileFromChangeEntry(tc.entry); got != nil {
				t.Fatalf("diffFileFromChangeEntry() = %#v, want nil", got)
			}
		})
	}
}

// TestGetChangedFilesBetweenCommits_GitlinkMoved checks that a moved submodule pointer is reported.
// Before the fix, a commit that only moved a gitlink returned no changed files.
func TestGetChangedFilesBetweenCommits_GitlinkMoved(t *testing.T) {
	t.Parallel()

	repo, err := gogit.Init(memory.NewStorage(), nil)
	if err != nil {
		t.Fatalf("init: %v", err)
	}

	oldPin := plumbing.NewHash("1111111111111111111111111111111111111111")
	newPin := plumbing.NewHash("2222222222222222222222222222222222222222")

	readme := storeBlob(t, repo.Storer, "readme")

	commitWithPin := func(pin plumbing.Hash) plumbing.Hash {
		vendor := storeTree(t, repo.Storer, []object.TreeEntry{
			{Name: "lib", Mode: filemode.Submodule, Hash: pin},
		})
		root := storeTree(t, repo.Storer, []object.TreeEntry{
			{Name: "README.md", Mode: filemode.Regular, Hash: readme},
			{Name: "vendor", Mode: filemode.Dir, Hash: vendor},
		})

		return storeCommit(t, repo.Storer, root)
	}

	oldCommit := commitWithPin(oldPin)
	newCommit := commitWithPin(newPin)

	changed, err := GetChangedFilesBetweenCommits(repo, oldCommit, newCommit)
	if err != nil {
		t.Fatalf("GetChangedFilesBetweenCommits() error = %v", err)
	}

	if len(changed) != 1 {
		t.Fatalf("GetChangedFilesBetweenCommits() returned %d entries, want 1: %+v", len(changed), changed)
	}

	from, to := changed[0].From, changed[0].To
	if from == nil || to == nil {
		t.Fatalf("changed entry = %+v, want both sides set", changed[0])
	}

	for _, f := range []struct {
		side string
		hash plumbing.Hash
		got  interface {
			Hash() plumbing.Hash
			Mode() filemode.FileMode
			Path() string
		}
	}{
		{side: "From", hash: oldPin, got: from},
		{side: "To", hash: newPin, got: to},
	} {
		if f.got.Path() != "vendor/lib" {
			t.Errorf("%s.Path() = %q, want %q", f.side, f.got.Path(), "vendor/lib")
		}

		if f.got.Mode() != filemode.Submodule {
			t.Errorf("%s.Mode() = %v, want %v", f.side, f.got.Mode(), filemode.Submodule)
		}

		if f.got.Hash() != f.hash {
			t.Errorf("%s.Hash() = %s, want %s", f.side, f.got.Hash(), f.hash)
		}
	}
}

func storeBlob(t *testing.T, s storer.EncodedObjectStorer, content string) plumbing.Hash {
	t.Helper()

	obj := s.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)

	w, err := obj.Writer()
	if err != nil {
		t.Fatalf("blob writer: %v", err)
	}

	if _, err = w.Write([]byte(content)); err != nil {
		t.Fatalf("write blob: %v", err)
	}

	if err = w.Close(); err != nil {
		t.Fatalf("close blob: %v", err)
	}

	hash, err := s.SetEncodedObject(obj)
	if err != nil {
		t.Fatalf("store blob: %v", err)
	}

	return hash
}

func storeTree(t *testing.T, s storer.EncodedObjectStorer, entries []object.TreeEntry) plumbing.Hash {
	t.Helper()

	obj := s.NewEncodedObject()
	if err := (&object.Tree{Entries: entries}).Encode(obj); err != nil {
		t.Fatalf("encode tree: %v", err)
	}

	hash, err := s.SetEncodedObject(obj)
	if err != nil {
		t.Fatalf("store tree: %v", err)
	}

	return hash
}

func storeCommit(t *testing.T, s storer.EncodedObjectStorer, tree plumbing.Hash) plumbing.Hash {
	t.Helper()

	sig := object.Signature{Name: "test", Email: "test@example.com", When: time.Unix(0, 0)}

	obj := s.NewEncodedObject()
	if err := (&object.Commit{Author: sig, Committer: sig, Message: "test", TreeHash: tree}).Encode(obj); err != nil {
		t.Fatalf("encode commit: %v", err)
	}

	hash, err := s.SetEncodedObject(obj)
	if err != nil {
		t.Fatalf("store commit: %v", err)
	}

	return hash
}
