package dbfactory_test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/free5gc/chf/internal/db"
	"github.com/free5gc/chf/internal/db/dbfactory"
	"github.com/free5gc/chf/pkg/factory"
)

type fixture struct {
	ctx     context.Context
	store   db.ChfDbOperation
	mongo   *mongo.Database
	interop bool
}

func openFixture(t *testing.T, indexes bool) fixture {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	namespace := os.Getenv("FREE5GC_DB_TEST_NAMESPACE")
	interop := namespace != ""
	if namespace == "" {
		namespace = fmt.Sprintf("db45_%s_%d", "chf", time.Now().UnixNano())
	}
	require.Regexp(t, regexp.MustCompile(`^db45_[a-z0-9_]{1,48}$`), namespace)
	if indexes {
		namespace += "_idx"
	}
	cfg := &factory.DbConfig{Type: "mongodb", EnsureIndexes: indexes}
	f := fixture{ctx: ctx, interop: interop}
	uri := os.Getenv("FREE5GC_TEST_MONGODB_URL")
	if uri == "" {
		t.Skip("set FREE5GC_TEST_MONGODB_URL to run MongoDB contracts")
	}
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Disconnect(ctx)) })
	f.mongo = client.Database(namespace)
	if !interop {
		t.Cleanup(func() { require.NoError(t, f.mongo.Drop(ctx)) })
	}
	cfg.Mongodb = &factory.Mongodb{Name: namespace, Url: uri}
	f.store, err = dbfactory.Open(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.store.Close(ctx)) })
	return f
}

func TestStoreContract(t *testing.T) {
	if testing.Short() {
		t.Skip("requires live databases")
	}
	for _, indexes := range []bool{false, true} {
		t.Run(fmt.Sprintf("mongodb/indexes=%t", indexes), func(t *testing.T) {
			f := openFixture(t, indexes)
			checkContract(t, f)
		})
	}
}

func (f fixture) seed(t *testing.T, collection string, doc db.Document) {
	t.Helper()
	_, err := f.mongo.Collection(collection).InsertOne(f.ctx, doc)
	require.NoError(t, err)
}

func checkContract(t *testing.T, f fixture) {
	ctx, store := f.ctx, f.store
	const ueID = "imsi-208930000000021"
	const group = 4242
	if !f.interop {
		f.seed(t, "policyData.ues.chargingData", db.Document{
			"ueId": ueID, "ratingGroup": group, "quota": "750", "unitCost": "3",
		})
	}
	quota, err := store.GetQuota(ctx, ueID, group)
	require.NoError(t, err)
	require.Equal(t, "750", quota.Quota)

	matched, err := store.PutQuota(ctx, quota, "700")
	require.NoError(t, err)
	require.True(t, matched)
	got, err := store.GetTariff(ctx, ueID, group)
	require.NoError(t, err)
	require.Equal(t, "700", got["quota"])
	matched, err = store.PutQuota(ctx, quota, "650")
	require.NoError(t, err)
	require.False(t, matched)
	require.Equal(t, "3", got["unitCost"])
	require.NotContains(t, got, "_id")
	_, err = store.GetTariff(ctx, "IMSI-208930000000021", group)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.GetQuota(ctx, ueID, group+2)
	require.ErrorIs(t, err, db.ErrNotFound)
}
