package app

import (
	"context"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/index"
)

// ReadView derives the visible gallery and its staging information from one
// transactional database snapshot. Callers coordinating external files should
// hold Service.Lock until they have opened those files.
func (s *Service) ReadView(ctx context.Context) (index.State, []AssetView, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return index.State{}, nil, err
	}
	return state, overlay(state), nil
}

// ReadPreview keeps the image and its blob identity on one snapshot without
// building or sorting a gallery for each visible card.
func (s *Service) ReadPreview(ctx context.Context, id domain.AssetID) (index.State, AssetView, error) {
	state, err := s.Store.LoadForPreview(ctx, id)
	if err != nil {
		return index.State{}, AssetView{}, err
	}
	view, ok := visibleAsset(state, id)
	if !ok {
		return index.State{}, AssetView{}, domain.ErrAssetNotFound
	}
	return state, view, nil
}
