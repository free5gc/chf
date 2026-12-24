package postgresql

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/free5gc/chf/internal/db"
)

const chargingFilter = " FROM policy_ues_charging_data WHERE doc->>'ueId' = $1" +
	" AND doc->'ratingGroup' = to_jsonb($2::bigint) ORDER BY id LIMIT 1"

func (s *store) GetQuota(ctx context.Context, ueID string, ratingGroup uint32) (db.Balance, error) {
	var id int64
	var record struct {
		Quota string `json:"quota"`
	}
	err := s.pool.QueryRow(ctx, "SELECT id, doc"+chargingFilter, ueID, int64(ratingGroup)).Scan(&id, &record)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Balance{}, db.ErrNotFound
	}
	return db.Balance{ID: id, Quota: record.Quota}, err
}

func (s *store) PutQuota(ctx context.Context, previous db.Balance, quota string) (bool, error) {
	id, ok := previous.ID.(int64)
	if !ok {
		return false, fmt.Errorf("invalid PostgreSQL charging row ID")
	}
	result, err := s.pool.Exec(ctx, `UPDATE policy_ues_charging_data
        SET doc = jsonb_set(doc, '{quota}', to_jsonb($3::text))
        WHERE id = $1 AND doc->'quota' = to_jsonb($2::text)`, id, previous.Quota, quota)
	return result.RowsAffected() == 1, err
}

func (s *store) GetTariff(ctx context.Context, ueID string, ratingGroup uint32) (db.Document, error) {
	var result db.Document
	err := s.pool.QueryRow(ctx, "SELECT doc - '_id'"+chargingFilter, ueID, int64(ratingGroup)).Scan(&result)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, db.ErrNotFound
	}
	return result, err
}
