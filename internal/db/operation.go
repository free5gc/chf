package db

import (
	"context"
	"errors"
)

type Document = map[string]any

var ErrNotFound = errors.New("charging data not found")

type Balance struct {
	ID    any
	Quota string
}

type ChfDbOperation interface {
	GetQuota(ctx context.Context, ueID string, ratingGroup uint32) (Balance, error)
	PutQuota(ctx context.Context, previous Balance, quota string) (bool, error)
	GetTariff(ctx context.Context, ueID string, ratingGroup uint32) (Document, error)
	Close(context.Context) error
}
