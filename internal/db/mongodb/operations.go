package mongodb

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/free5gc/chf/internal/db"
)

func chargingFilter(ueID string, ratingGroup uint32) bson.D {
	return bson.D{{Key: "ueId", Value: ueID}, {Key: "ratingGroup", Value: ratingGroup}}
}

func (s *store) GetQuota(ctx context.Context, ueID string, ratingGroup uint32) (db.Balance, error) {
	var record struct {
		ID    any    `bson:"_id"`
		Quota string `bson:"quota"`
	}
	err := s.database.Collection(chargingCollection).FindOne(ctx, chargingFilter(ueID, ratingGroup)).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return db.Balance{}, db.ErrNotFound
	}
	return db.Balance{ID: record.ID, Quota: record.Quota}, err
}

func (s *store) PutQuota(ctx context.Context, previous db.Balance, quota string) (bool, error) {
	filter := bson.M{"_id": previous.ID, "quota": previous.Quota}
	result, err := s.database.Collection(chargingCollection).UpdateOne(ctx, filter, bson.M{"$set": bson.M{"quota": quota}})
	if err != nil {
		return false, err
	}
	return result.MatchedCount == 1, nil
}

func (s *store) GetTariff(ctx context.Context, ueID string, ratingGroup uint32) (db.Document, error) {
	return readDocument(s.database.Collection(chargingCollection).FindOne(ctx, chargingFilter(ueID, ratingGroup)))
}

func (s *store) ensureIndexes(ctx context.Context) error {
	keys := bson.D{{Key: "ueId", Value: 1}, {Key: "ratingGroup", Value: 1}}
	_, err := s.database.Collection(chargingCollection).Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: keys, Options: options.Index().SetName("chf_ue_rating_exact"),
	})
	return err
}
