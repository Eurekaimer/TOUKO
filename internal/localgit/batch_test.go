package localgit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

func TestBatchBoundariesAndEarlyExit(t *testing.T) {
	ctx := t.Context()
	r, err := Init(ctx, filepath.Join(t.TempDir(), "gallery.git"), "main")
	if err != nil {
		t.Fatal(err)
	}
	contents := [][]byte{nil, bytes.Repeat([]byte("\n\x00payload\n"), 65536), []byte("last")}
	var entries []repository.GitEntry
	for _, data := range contents {
		id, err := r.CreateBlob(ctx, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, repository.GitEntry{SHA: string(id), Size: int64(len(data))})
	}
	count := 0
	err = r.ReadBlobs(ctx, entries, func(e repository.GitEntry, body io.Reader) error {
		data, err := io.ReadAll(body)
		if err != nil || !bytes.Equal(data, contents[count]) || e != entries[count] {
			return errors.New("wrong batch boundary")
		}
		count++
		return nil
	})
	if err != nil || count != len(entries) {
		t.Fatalf("read %d: %v", count, err)
	}
	stop := errors.New("invalid metadata")
	if err := r.ReadBlobs(ctx, entries, func(repository.GitEntry, io.Reader) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("early failure: %v", err)
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	err = r.ReadBlobs(child, entries, func(repository.GitEntry, io.Reader) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	for _, e := range []repository.GitEntry{{SHA: entries[2].SHA, Size: 1}, {SHA: strings.Repeat("a", 40), Size: 1}, entries[1]} {
		err := r.ReadBlobs(ctx, []repository.GitEntry{e}, func(repository.GitEntry, io.Reader) error { return nil })
		if !errors.Is(err, domain.ErrRepositoryCorrupt) {
			t.Fatalf("accepted missing, mis-sized or undrained object: %v", err)
		}
	}
}
