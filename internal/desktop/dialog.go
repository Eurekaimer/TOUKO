package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/egoist/mygo"
)

type dialogBridge struct {
	window    *mygo.Window
	clipboard *clipboardBridge
	mu        sync.Mutex
	lastDir   string
}

func (d *dialogBridge) PickImages(ctx context.Context) (clipboardBatch, error) {
	if err := d.clipboard.requireCaller(ctx, false); err != nil {
		return clipboardBatch{}, err
	}
	if !d.mu.TryLock() {
		return clipboardBatch{}, errors.New("an image picker is already open")
	}
	defer d.mu.Unlock()
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent: d.window, Title: "选择要上传的图片", Multiple: true, DefaultPath: d.lastDir,
		Filters: []mygo.FileFilter{{
			Name: "图片", Extensions: []string{"png", "jpg", "jpeg", "gif", "webp"},
			MIMETypes: []string{"image/png", "image/jpeg", "image/gif", "image/webp"},
		}},
	})
	if err != nil {
		return clipboardBatch{}, errors.New("could not open the image picker")
	}
	return d.selection(ctx, paths)
}

func (d *dialogBridge) selection(ctx context.Context, paths []string) (clipboardBatch, error) {
	if len(paths) == 0 {
		return clipboardBatch{Files: []clipboardFile{}}, nil
	}
	d.lastDir = filepath.Dir(paths[0])
	sources, err := fileSources(paths)
	if err != nil {
		return clipboardBatch{}, err
	}
	return d.clipboard.stage(ctx, sources)
}

func (d *dialogBridge) Release(ctx context.Context, token string) error {
	return d.clipboard.Release(ctx, token)
}
