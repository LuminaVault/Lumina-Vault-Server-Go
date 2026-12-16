package mcpoauth_test

import (
	"context"
	"flag"
	"fmt"
	"lumina/internal/db"
	"lumina/internal/dbtest"
	"lumina/internal/migrations"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// One container serves every test here: the migrated and seeded database is a
// template, and each test gets its own copy of it.
var (
	admin  *pgxpool.Pool
	dsn    string
	copies atomic.Int64
)

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	flag.Parse()
	if testing.Short() {
		return m.Run() // as dbtest: database skips each test
	}
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, dbtest.Image,
		tcpostgres.WithDatabase("template_lv"), tcpostgres.WithUsername("lv"), tcpostgres.WithPassword("lv"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(2*time.Minute)),
	)
	if ctr != nil {
		defer func() { _ = testcontainers.TerminateContainer(ctr) }()
	}
	if err == nil {
		dsn, err = ctr.ConnectionString(ctx, "sslmode=disable")
	}
	if err == nil {
		err = fillTemplate(ctx)
	}
	if err == nil {
		admin, err = db.Open(ctx, databaseURL("postgres"))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "start postgres:", err)
		return 1
	}
	defer admin.Close()
	return m.Run()
}

func fillTemplate(ctx context.Context) error {
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close() // CREATE DATABASE needs the template to have no users
	if err := migrations.Up(ctx, pool, migrations.SQL()); err != nil {
		return err
	}
	seed, err := os.ReadFile("../../../parity/seed/base.sql")
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, string(seed))
	return err
}

func databaseURL(name string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		panic(err)
	}
	u.Path = "/" + name
	return u.String()
}

func database(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if admin == nil {
		t.Skip("integration test (needs Docker); skipped with -short")
	}
	name := fmt.Sprintf("t%d", copies.Add(1))
	_, err := admin.Exec(context.Background(), `CREATE DATABASE `+name+` TEMPLATE template_lv`)
	require.NoError(t, err)
	pool, err := db.Open(context.Background(), databaseURL(name))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}
