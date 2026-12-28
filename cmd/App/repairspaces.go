package main

import (
	"context"
	"fmt"
	"io"
	"lumina/internal/config"
	"lumina/internal/db"
	"lumina/internal/ids"
	"lumina/internal/modules/vault"
	"lumina/internal/vaultpaths"
)

// repairDeletedSpaces puts in the trash the notes that deleting a Space used to
// leave behind (vault.Files.RepairDeletedSpaces). It only counts them unless
// --apply is given, and prints one line per vault: an id and a number, no paths.
// Run it by hand in the API's container, once.
func repairDeletedSpaces(ctx context.Context, cfg config.Config, cmd Command, out io.Writer) error {
	pool, err := db.Open(ctx, db.DSN(cfg))
	if err != nil {
		return err
	}
	defer pool.Close()
	apply := cmd.Flags["apply"] == "true"
	found, err := vault.NewFiles(pool, vaultpaths.Paths{Root: cfg.VaultRootPath}).RepairDeletedSpaces(ctx, apply)
	total := 0
	for _, r := range found {
		total += r.Notes
		if _, err := fmt.Fprintf(out, "vault %s: %d notes\n", ids.Upper(r.Vault), r.Notes); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	what := "would go to the trash; run again with --apply to do it"
	if apply {
		what = "moved to the trash"
	}
	_, err = fmt.Fprintf(out, "%d notes in %d vaults %s\n", total, len(found), what)
	return err
}
