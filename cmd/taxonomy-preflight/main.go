// taxonomy-preflight rehearses the current tree's upgrade inside a rolled-back savepoint.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/config"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/pkg/database"
)

const exitNeedsReviewedReplacement = 2

func main() { os.Exit(run()) }

func run() int {
	tenant := flag.String("tenant-id", "", "dataset identity to inspect")
	runID := flag.String("run-id", "", "reviewed active directory run UUID")

	flag.Parse()

	id, err := uuid.Parse(*runID)
	if err != nil || id == uuid.Nil || strings.TrimSpace(*tenant) == "" || strings.TrimSpace(*tenant) != *tenant {
		slog.Error("an explicit -tenant-id and nonzero -run-id are required")

		return 1
	}

	cfg, err := loadPreflightConfig()
	if err != nil {
		slog.Error("valid configuration with an explicit DATABASE_URL is required")

		return 1
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL, database.WithPoolConfig(cfg.Database.PoolConfig()))
	if err != nil {
		slog.Error("taxonomy preflight could not connect to the database")

		return 1
	}
	defer db.Close()

	report, err := repository.NewTaxonomyRepository(db).PreflightTaxonomyUpgrade(ctx, *tenant, id)
	if err != nil {
		slog.Error("taxonomy preflight failed; check the selected live identity, migration version and database availability")

		return 1
	}

	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		slog.Error("taxonomy preflight could not write its report")

		return 1
	}

	if !report.Ready {
		return exitNeedsReviewedReplacement
	}

	return 0
}

var errPreflightConfiguration = errors.New("valid configuration with an explicit DATABASE_URL is required")

func loadPreflightConfig() (*config.Config, error) {
	cfg, err := config.Load()
	if err != nil || cfg.Database.URL == "" || strings.TrimSpace(os.Getenv("DATABASE_URL")) == "" {
		return nil, errPreflightConfiguration
	}

	return cfg, nil
}
