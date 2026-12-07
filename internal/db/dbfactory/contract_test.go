package dbfactory_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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
	pg      *pgx.Conn
	interop bool
}

func openFixture(t *testing.T, backend string, indexes bool) fixture {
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
	cfg := &factory.DbConfig{Type: backend, EnsureIndexes: indexes}
	f := fixture{ctx: ctx, interop: interop}
	switch backend {
	case "mongodb":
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
	case "postgresql":
		uri := os.Getenv("FREE5GC_TEST_POSTGRESQL_URL")
		if uri == "" {
			t.Skip("set FREE5GC_TEST_POSTGRESQL_URL to run PostgreSQL contracts")
		}
		parsed, err := url.Parse(uri)
		require.NoError(t, err)
		params := parsed.Query()
		require.Empty(t, params.Get("search_path"), "contract suite manages its own search path")
		conn, err := pgx.Connect(ctx, uri)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.Close(ctx)) })
		_, err = conn.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+namespace)
		require.NoError(t, err)
		if !interop {
			t.Cleanup(func() {
				_, dropErr := conn.Exec(ctx, "DROP SCHEMA "+namespace+" CASCADE")
				require.NoError(t, dropErr)
			})
		}
		_, err = conn.Exec(ctx, "SET search_path TO "+namespace)
		require.NoError(t, err)
		f.pg = conn
		params.Set("search_path", namespace)
		parsed.RawQuery = params.Encode()
		cfg.Postgresql = &factory.PostgresqlConfig{URL: parsed.String()}
	}
	var err error
	f.store, err = dbfactory.Open(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.store.Close(ctx)) })
	return f
}

func TestStoreContract(t *testing.T) {
	if testing.Short() {
		t.Skip("requires live databases")
	}
	for _, backend := range []string{"mongodb", "postgresql"} {
		for _, indexes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/indexes=%t", backend, indexes), func(t *testing.T) {
				f := openFixture(t, backend, indexes)
				checkContract(t, f)
			})
		}
	}
}

func (f fixture) seed(t *testing.T, collection, table string, doc db.Document) {
	t.Helper()
	if f.mongo != nil {
		_, err := f.mongo.Collection(collection).InsertOne(f.ctx, doc)
		require.NoError(t, err)
	} else {
		_, err := f.pg.Exec(f.ctx, "INSERT INTO "+table+" (doc) VALUES ($1::jsonb)", doc)
		require.NoError(t, err)
	}
}

func checkContract(t *testing.T, f fixture) {
	ctx, store := f.ctx, f.store
	const ueID = "imsi-208930000000021"
	const group = 4242
	if !f.interop {
		f.seed(t, "policyData.ues.chargingData", "policy_ues_charging_data", db.Document{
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
	_, err = store.GetQuota(ctx, "IMSI-208930000000021", group)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.GetTariff(ctx, "IMSI-208930000000021", group)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.GetQuota(ctx, ueID, group+2)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestReplacedPostgresBalance(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	f := openFixture(t, "postgresql", false)
	const ue = "imsi-replaced-balance"
	doc := db.Document{"ueId": ue, "ratingGroup": 1234, "quota": "100"}
	f.seed(t, "policyData.ues.chargingData", "policy_ues_charging_data", doc)
	old, err := f.store.GetQuota(f.ctx, ue, 1234)
	require.NoError(t, err)
	_, err = f.pg.Exec(f.ctx, "DELETE FROM policy_ues_charging_data WHERE id=$1", old.ID)
	require.NoError(t, err)
	f.seed(t, "policyData.ues.chargingData", "policy_ues_charging_data", doc)
	matched, err := f.store.PutQuota(f.ctx, old, "50")
	require.NoError(t, err)
	require.False(t, matched)
	current, err := f.store.GetQuota(f.ctx, ue, 1234)
	require.NoError(t, err)
	require.Equal(t, "100", current.Quota)
	require.NotEqual(t, old.ID, current.ID)
}
