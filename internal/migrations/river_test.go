package migrations_test

import (
	"context"
	"lumina/internal/dbtest"
	"lumina/internal/migrations"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/stretchr/testify/require"
)

const riverVersion = 16 // 00016_river.sql

func riverMigrator(t *testing.T, pool *pgxpool.Pool) *rivermigrate.Migrator[pgx.Tx] {
	t.Helper()
	m, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	require.NoError(t, err)
	return m
}

// riverSchema describes everything named river*, one line a fact. Names are
// included: a later River migration refers to constraints and indexes by name.
func riverSchema(t *testing.T, pool *pgxpool.Pool) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for what, query := range map[string]string{
		"relations": `SELECT concat_ws(' ', relname, relkind, relpersistence) FROM pg_class
			WHERE relnamespace = 'public'::regnamespace AND relname LIKE 'river%' ORDER BY 1`,
		// The position is counted, because attnum skips dropped columns.
		"columns": `SELECT concat_ws(' ', c.relname, row_number() OVER (PARTITION BY c.oid ORDER BY a.attnum), a.attname,
				format_type(a.atttypid, a.atttypmod), a.attnotnull, pg_get_expr(d.adbin, d.adrelid))
			FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
			LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
			WHERE c.relnamespace = 'public'::regnamespace AND c.relname LIKE 'river%' AND c.relkind = 'r'
				AND a.attnum > 0 AND NOT a.attisdropped ORDER BY c.relname, a.attnum`,
		"constraints": `SELECT concat_ws(' ', conrelid::regclass, conname, pg_get_constraintdef(oid)) FROM pg_constraint
			WHERE conrelid::regclass::text LIKE 'river%' ORDER BY 1`,
		"indexes": `SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND tablename LIKE 'river%' ORDER BY 1`,
		"triggers": `SELECT pg_get_triggerdef(oid) FROM pg_trigger
			WHERE NOT tgisinternal AND tgrelid::regclass::text LIKE 'river%' ORDER BY 1`,
		"functions": `SELECT pg_get_functiondef(oid) FROM pg_proc
			WHERE pronamespace = 'public'::regnamespace AND proname LIKE 'river%' ORDER BY 1`,
		"enums": `SELECT concat_ws(' ', t.typname, row_number() OVER (PARTITION BY t.oid ORDER BY e.enumsortorder), e.enumlabel)
			FROM pg_enum e JOIN pg_type t ON t.oid = e.enumtypid WHERE t.typname LIKE 'river%' ORDER BY t.typname, e.enumsortorder`,
	} {
		out[what] = strs(t, pool, query)
	}
	return out
}

// 00016 is written from River's own migrations. On a database goose built,
// River's migrator must find nothing missing and nothing to do, so that the
// next River version's migrations continue from here.
func TestRiverMigratorFindsNothingToApply(t *testing.T) {
	ctx := context.Background()
	m := riverMigrator(t, migrated(t))

	res, err := m.Validate(ctx, nil)
	require.NoError(t, err)
	require.True(t, res.OK, "missing River migrations: %v", res.Messages)

	existing, err := m.ExistingVersions(ctx)
	require.NoError(t, err)
	require.Len(t, existing, len(m.AllVersions()))

	applied, err := m.Migrate(ctx, rivermigrate.DirectionUp, nil)
	require.NoError(t, err)
	require.Empty(t, applied.Versions)
}

func TestRiverSchemaMatchesRiverMigrate(t *testing.T) {
	ctx := context.Background()
	goosed, reference := migrated(t), dbtest.Postgres(t)
	_, err := riverMigrator(t, reference).Migrate(ctx, rivermigrate.DirectionUp, nil)
	require.NoError(t, err)

	want, got := riverSchema(t, reference), riverSchema(t, goosed)
	for what := range want {
		// River 004 drops the only trigger.
		if what != "triggers" {
			require.NotEmpty(t, want[what], what)
		}
		require.Equal(t, want[what], got[what], what)
	}
	const rows = `SELECT concat_ws(' ', line, version) FROM river_migration ORDER BY version`
	require.Equal(t, strs(t, reference, rows), strs(t, goosed, rows))
}

func TestRiverMigrationGoesDownAndUp(t *testing.T) {
	ctx := context.Background()
	pool := migrated(t)
	before := riverSchema(t, pool)
	require.NotEmpty(t, before["relations"])

	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.SQL())
	require.NoError(t, err)
	_, err = p.DownTo(ctx, riverVersion-1)
	require.NoError(t, err)
	for what, left := range riverSchema(t, pool) {
		require.Empty(t, left, what)
	}
	require.NoError(t, migrations.Up(ctx, pool, migrations.SQL()))
	require.Equal(t, before, riverSchema(t, pool))
}
