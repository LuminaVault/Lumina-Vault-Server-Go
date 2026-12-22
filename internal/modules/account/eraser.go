package account

import (
	"context"
	"lumina/internal/ids"
	"lumina/internal/modules/account/db"
	"strings"

	"github.com/google/uuid"
)

// TenantDataEraser's lists. The schema test (module_test.go) fails when a
// table with a tenant_id or user_id column neither cascades from users nor
// appears in one of them, as Swift's AccountDeletionTests does.
var (
	// ErasedTables are deleted outright, WHERE tenant_id = <user id>.
	ErasedTables = []string{
		"agent_rooms",
		"device_command_queue",
		"idempotency_keys",
		"embedding_usage",
		"retrieval_telemetry_events",
		"retrieval_leak_reports",
	}
	// AnonymizedTables keep their rows with the personal identifier removed.
	AnonymizedTables = []string{"billing_event_logs", "vault_activity_events"}
	// ErasedFirst are emptied before the cascade starts. Each goes with the
	// user or their vault, and has two or more ON DELETE SET NULL links to
	// other rows that go too. Postgres checks a row's remaining links again
	// the second time it clears one, and fails the delete when the user or
	// the vault is gone by then. Whether it is depends on the order the
	// foreign keys were created in, so it differs between databases with the
	// same schema. The schema test (cascade_test.go) finds a new such table.
	ErasedFirst = map[string]bool{
		"commitments": true, "ingestion_items": true, "memories": true,
		"router_executions": true, "conversation_messages": true,
		"kanban_cards": true, "kanban_boards": true,
		"vault_trash": true, "vault_files": true, "spaces": true,
	}
	// HandledElsewhere: provider_failover_events.tenant_id is ON DELETE SET NULL.
	HandledElsewhere = []string{"provider_failover_events"}
)

// DeletedActorName replaces actor_name on activity the user left in vaults
// that outlive them.
const DeletedActorName = "Deleted user"

// Erase is TenantDataEraser.erase: the tenant rows no ON DELETE CASCADE from
// users reaches, in Swift's order, then the tables in ErasedFirst. Run it in
// the users-delete transaction.
func Erase(ctx context.Context, q *db.Queries, tenant uuid.UUID) error {
	for _, erase := range []func(context.Context, uuid.UUID) error{
		q.EraseAgentRooms,
		q.EraseDeviceCommandQueue,
		q.EraseIdempotencyKeys,
		q.EraseEmbeddingUsage,
		q.EraseRetrievalTelemetryEvents,
		q.EraseRetrievalLeakReports,
	} {
		if err := erase(ctx, tenant); err != nil {
			return err
		}
	}
	lower := strings.ToLower(ids.Upper(tenant))
	if err := q.EraseSpendBuckets(ctx, db.EraseSpendBucketsParams{TenantKey: "tenant:" + lower, FreelaneKey: "freelane:tenant:" + lower}); err != nil {
		return err
	}
	// Billing records are a legal retention obligation: kept, user_id nulled.
	if err := q.AnonymizeBillingEvents(ctx, tenant); err != nil {
		return err
	}
	if err := q.AnonymizeVaultActivity(ctx, db.AnonymizeVaultActivityParams{ActorName: DeletedActorName, ActorUserID: tenant}); err != nil {
		return err
	}
	// vault_memberships.created_by_user_id is ON DELETE RESTRICT: clear every
	// row that names the user before the users delete. Not in Swift's eraser,
	// which had the same bug (every registered account answered 500).
	if err := q.EraseOwnVaultMemberships(ctx, tenant); err != nil {
		return err
	}
	if err := q.CreditMembershipsToMembers(ctx, tenant); err != nil {
		return err
	}
	return eraseFirst(ctx, q, tenant)
}

// eraseFirst empties the tables in ErasedFirst, the rows that point at others
// before the rows they point at.
func eraseFirst(ctx context.Context, q *db.Queries, tenant uuid.UUID) error {
	erase := []func(context.Context, uuid.UUID) error{
		q.EraseCommitments,
		q.EraseIngestionItems,
		q.EraseMemories,
		q.EraseRouterExecutions,
		q.EraseConversationMessages,
		q.EraseKanbanCards,
		q.EraseKanbanBoards,
	}
	// Go-only table: a database only Swift has migrated does not have it.
	trash, err := q.HasVaultTrash(ctx)
	if err != nil {
		return err
	}
	if trash {
		erase = append(erase, q.EraseVaultTrash)
	}
	for _, f := range append(erase, q.EraseVaultFiles, q.EraseSpaces) {
		if err := f(ctx, tenant); err != nil {
			return err
		}
	}
	return nil
}
