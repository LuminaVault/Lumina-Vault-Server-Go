package memorystore

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func insertImport(t *testing.T, pool *pgxpool.Pool, tenant, memory uuid.UUID, kind, version string) {
	t.Helper()
	ctx := context.Background()
	batch := uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO ingestion_batches (id, tenant_id, created_at, updated_at) VALUES ($1, $2, NOW(), NOW())`, batch, tenant)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO ingestion_items (id, tenant_id, batch_id, kind, state, memory_id, pipeline_version)
		VALUES ($1, $2, $3, $4, 'completed', $5, $6)`, uuid.New(), tenant, batch, kind, memory, version)
	require.NoError(t, err)
}

func reviewStateOf(t *testing.T, r *Repository, tenant, id uuid.UUID) string {
	t.Helper()
	m, err := r.Find(context.Background(), tenant, id)
	require.NoError(t, err)
	require.NotNil(t, m)
	return m.ReviewState
}

// flag runs FlagUncheckedImports and returns this tenant's count: the other subtests
// share the database.
func flag(t *testing.T, r *Repository, tenant uuid.UUID) int {
	t.Helper()
	flagged, err := r.FlagUncheckedImports(context.Background())
	require.NoError(t, err)
	return flagged[tenant]
}

func testFlagUncheckedImports(t *testing.T, pool *pgxpool.Pool) {
	ctx := context.Background()
	tenant, other := newTenant(t, pool), newTenant(t, pool)
	r := New(pool, nil)
	imported := func(tenant uuid.UUID, kind, version, state string) uuid.UUID {
		m := create(t, r, CreateParams{Tenant: tenant, Content: "imported", ReviewState: state})
		insertImport(t, pool, tenant, m.ID, kind, version)
		return m.ID
	}
	old := imported(tenant, "file", "multimodal-v2", ReviewAuto)
	theirs := imported(other, "file", "multimodal-v2", ReviewAuto)
	edited := imported(tenant, "file", "multimodal-v2", ReviewAuto)
	require.NoError(t, r.RecordContribution(ctx, tenant, edited, UserContribution(OperationUpdate, SourceManual, nil)))
	unchanged := map[string]uuid.UUID{
		ReviewAuto + " read properly": imported(tenant, "file", "multimodal-v3", ReviewAuto),
		ReviewAuto + " later version": imported(tenant, "file", "multimodal-v4", ReviewAuto),
		ReviewAuto + " a link":        imported(tenant, "url", "multimodal-v2", ReviewAuto),
		ReviewAuto + " not imported":  create(t, r, CreateParams{Tenant: tenant, Content: "typed"}).ID,
		ReviewAuto + " edited":        edited,
		ReviewApproved:                imported(tenant, "file", "multimodal-v2", ReviewApproved),
		ReviewRejected:                imported(tenant, "file", "multimodal-v2", ReviewRejected),
	}

	flagged, err := r.FlagUncheckedImports(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, flagged[tenant])
	assert.Equal(t, 1, flagged[other])
	assert.Equal(t, ReviewPending, reviewStateOf(t, r, tenant, old))
	assert.Equal(t, ReviewPending, reviewStateOf(t, r, other, theirs))
	for name, id := range unchanged {
		assert.Contains(t, name, reviewStateOf(t, r, tenant, id), name)
	}

	assert.Zero(t, flag(t, r, tenant), "a second run changes nothing")
	require.NoError(t, r.UpdateReviewState(ctx, tenant, old, ReviewApproved))
	assert.Zero(t, flag(t, r, tenant), "a confirmed memory is not flagged again")
	assert.Equal(t, ReviewApproved, reviewStateOf(t, r, tenant, old))
}

// A flagged import leaves each search until it is confirmed. Any other pending memory,
// such as one the compile job made, stays.
func testFlaggedImportsAreHidden(t *testing.T, pool *pgxpool.Pool) {
	ctx := context.Background()
	tenant := newTenant(t, pool)
	r := New(pool, nil)
	v := vec(t, "same")
	old := create(t, r, CreateParams{Tenant: tenant, Content: "zarquon imported", Embedding: v})
	insertImport(t, pool, tenant, old.ID, "file", "multimodal-v2")
	compiled := create(t, r, CreateParams{Tenant: tenant, Content: "zarquon compiled", Embedding: v, ReviewState: ReviewPending})

	searches := map[string]func() ([]SearchResult, error){
		"semantic": func() ([]SearchResult, error) { return r.SemanticSearch(ctx, tenant, v, 10, SearchOptions{}) },
		"lexical":  func() ([]SearchResult, error) { return r.LexicalSearch(ctx, tenant, "zarquon", 10, SearchOptions{}) },
		"any word": func() ([]SearchResult, error) {
			return r.AnyWordSearch(ctx, tenant, "giraffe zarquon", 10, SearchOptions{})
		},
	}
	expect := func(when string, want ...uuid.UUID) {
		t.Helper()
		for name, search := range searches {
			hits, err := search()
			require.NoError(t, err)
			got := make([]uuid.UUID, len(hits))
			for i, hit := range hits {
				got[i] = hit.ID
			}
			assert.ElementsMatch(t, want, got, "%s, %s", name, when)
		}
	}
	expect("before", old.ID, compiled.ID)
	require.Equal(t, 1, flag(t, r, tenant))
	expect("flagged", compiled.ID)
	pending, err := r.ListPaginated(ctx, ListParams{Tenant: tenant, Health: HealthPending, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, pending, 2, "the Pending filter still lists both")
	require.NoError(t, r.UpdateReviewState(ctx, tenant, old.ID, ReviewApproved))
	expect("confirmed", old.ID, compiled.ID)
}
