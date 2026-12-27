package localgit

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// ReadBlobs streams a snapshot through one Git process. exec copies stdin
// concurrently: writing all requests before reading could fill both pipes.
func (r *Repository) ReadBlobs(ctx context.Context, entries []repository.GitEntry, visit func(repository.GitEntry, io.Reader) error) error {
	if len(entries) == 0 {
		return ctx.Err()
	}
	var ids bytes.Buffer
	ids.Grow(len(entries) * 41)
	for _, e := range entries {
		if err := validateID(e.SHA); err != nil {
			return err
		}
		ids.WriteString(e.SHA)
		ids.WriteByte('\n')
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := command(child, r.path, "cat-file", "--batch", "--buffer")
	cmd.Stdin = &ids
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	in := bufio.NewReaderSize(pipe, 64<<10)
	for _, e := range entries {
		if err = readBatchBlob(in, e, visit); err != nil {
			// Git may still be writing a large object or waiting for input.
			cancel()
			break
		}
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	return waitErr
}

func readBatchBlob(in *bufio.Reader, e repository.GitEntry, visit func(repository.GitEntry, io.Reader) error) error {
	header, err := in.ReadSlice('\n')
	if err != nil {
		return fmt.Errorf("git cat-file %s: %w", e.SHA, err)
	}
	want := e.SHA + " blob " + strconv.FormatInt(e.Size, 10) + "\n"
	if e.Size < 0 || string(header) != want {
		return fmt.Errorf("%w: unexpected git cat-file header for %s: %q", domain.ErrRepositoryCorrupt, e.SHA, header)
	}
	body := &io.LimitedReader{R: in, N: e.Size}
	if err := visit(e, body); err != nil {
		return err
	}
	if b, err := in.ReadByte(); body.N != 0 || err != nil || b != '\n' {
		return fmt.Errorf("%w: incomplete git blob %s", domain.ErrRepositoryCorrupt, e.SHA)
	}
	return nil
}
