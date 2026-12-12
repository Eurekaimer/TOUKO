package app

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/Eurekaimer/TOUKO/internal/domain"
)

type PublishProgress struct {
	Phase       string `json:"phase"`
	AssetID     string `json:"asset_id,omitempty"`
	AssetName   string `json:"asset_name,omitempty"`
	ObjectPath  string `json:"object_path,omitempty"`
	ItemStatus  string `json:"item_status,omitempty"`
	ItemPercent int    `json:"item_percent"`
	Completed   int    `json:"completed"`
	Total       int    `json:"total"`
	BytesDone   int64  `json:"bytes_done"`
	BytesTotal  int64  `json:"bytes_total"`
	URL         string `json:"url,omitempty"`
	Message     string `json:"message,omitempty"`
}

type publishProgressKey struct{}

func WithPublishProgress(ctx context.Context, fn func(PublishProgress)) context.Context {
	return context.WithValue(ctx, publishProgressKey{}, fn)
}
func ReportPublishProgress(ctx context.Context, p PublishProgress) {
	if fn, _ := ctx.Value(publishProgressKey{}).(func(PublishProgress)); fn != nil {
		fn(p)
	}
}

type publishBatch struct {
	mu       sync.Mutex
	progress PublishProgress
}

func (b *publishBatch) item(ctx context.Context, asset domain.Asset, path, status, url string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	percent := 0
	switch status {
	case "uploading":
		percent = 25
	case "done":
		percent = 100
		b.progress.Completed++
		b.progress.BytesDone += asset.Object.Size
	}
	p := b.progress
	p.AssetID, p.AssetName, p.ObjectPath = asset.ID.String(), asset.OriginalName, path
	p.ItemStatus, p.ItemPercent, p.URL = status, percent, url
	ReportPublishProgress(ctx, p)
}

// Join all workers before the caller can remove staging files or close a store.
func parallelPublish(ctx context.Context, count int, upload func(context.Context, int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(8, count) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= count {
					return
				}
				if err := upload(ctx, i); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}
