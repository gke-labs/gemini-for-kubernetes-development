package commands

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/clients"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/commands/common"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/k8s"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
)

func startPeriodicCleanup(ctx context.Context) {
	log := klog.FromContext(ctx)
	log.Info("Starting periodic cleanup task")

	tmpInterval := common.GetEnvDuration("CLEANUP_TMP_INTERVAL", 1*time.Hour)
	goInterval := common.GetEnvDuration("CLEANUP_GO_INTERVAL", 6*time.Hour)

	// Ticker for tmp directory cleanup
	tmpTicker := time.NewTicker(tmpInterval)
	defer tmpTicker.Stop()

	// Ticker for go cache cleanup
	var goTickerChan <-chan time.Time
	if goInterval > 0 {
		goTicker := time.NewTicker(goInterval)
		defer goTicker.Stop()
		goTickerChan = goTicker.C
	}

	// Initial cleanup - only for TMP, not Go (to avoid wiping cache on every restart)
	performTmpCleanup(ctx)

	for {
		select {
		case <-tmpTicker.C:
			performTmpCleanup(ctx)
		case <-goTickerChan:
			performGoCleanup(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func performTmpCleanup(ctx context.Context) {
	log := klog.FromContext(ctx)
	log.Info("Running periodic TMPDIR cleanup")

	maxAge := common.GetEnvDuration("CLEANUP_TMP_MAX_AGE", 24*time.Hour)

	// 1. Clean up TMPDIR
	tmpDir := os.Getenv("TMPDIR")
	if tmpDir != "" {
		cleanOldFiles(ctx, tmpDir, maxAge)
	}

	// 2. Clean up GOTMPDIR
	goTmpDir := os.Getenv("GOTMPDIR")
	if goTmpDir != "" {
		// Normalize paths before comparison
		cleanTmp := filepath.Clean(tmpDir)
		cleanGoTmp := filepath.Clean(goTmpDir)
		if cleanGoTmp != cleanTmp {
			cleanOldFiles(ctx, goTmpDir, maxAge)
		}
	}
}

func performGoCleanup(ctx context.Context) {
	// The reviewer noted that Go 1.15+ automatically manages its build cache.
	// Unconditional 'go clean -cache' can break active builds.
	// We only run this if explicitly enabled via environment variable.
	if os.Getenv("CLEANUP_GO_CACHE_ENABLED") != "true" {
		return
	}

	log := klog.FromContext(ctx)

	// Check if 'go' command exists
	if _, err := exec.LookPath("go"); err != nil {
		return
	}

	log.Info("Running periodic Go cache cleanup")

	// Clean up Go build cache (this includes test cache)
	cmd := exec.CommandContext(ctx, "go", "clean", "-cache")
	if err := cmd.Run(); err != nil {
		log.Error(err, "failed to run go clean -cache")
	}
}

func cleanOldFiles(ctx context.Context, dir string, maxAge time.Duration) {
	log := klog.FromContext(ctx)

	dir = filepath.Clean(dir)
	// Safety check: don't clean root or very short paths
	if dir == "/" || dir == "" || len(dir) < 2 {
		log.Error(nil, "Refusing to clean directory (too dangerous or invalid)", "path", dir)
		return
	}

	now := time.Now()

	// We'll collect directories to try and remove them after their contents.
	var dirs []string

	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}

		// Don't delete the root directory being cleaned
		if path == dir {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return nil
		}

		age := now.Sub(info.ModTime())

		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}

		// Don't delete very recent files
		if age > maxAge {
			log.Info("Removing old file", "path", path, "age", age)
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				log.Error(err, "failed to remove old file", "path", path)
			}
		}
		return nil
	})

	if err != nil {
		log.Error(err, "error walking directory for cleanup", "path", dir)
	}

	// Remove empty directories in reverse order (bottom-up)
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		info, err := os.Stat(d)
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > maxAge {
			// os.Remove only succeeds if the directory is empty
			if err := os.Remove(d); err == nil {
				log.Info("Removed old empty directory", "path", d)
			}
		}
	}
}

type CleanupFlags struct {
	OlderThan time.Duration
	Overseer  bool
	DryRun    bool
}

func NewCleanupCommand(ctx context.Context) *cobra.Command {
	var flags CleanupFlags

	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Delete sandboxes older than a specified duration",
		Example: `  # List the sandboxes older than 3 days, then delete them
  factory cleanup --older-than 72h --dry-run
  factory cleanup --older-than 72h`,
		RunE: func(_ *cobra.Command, _ []string) error {
			kubeClient, err := clients.NewKubernetesClient()
			if err != nil {
				return fmt.Errorf("creating k8s client: %w", err)
			}
			manager := k8s.NewManager(kubeClient)

			list, err := manager.ListSandboxes(ctx, rootFlags.Namespace)
			if err != nil {
				return fmt.Errorf("listing sandboxes: %w", err)
			}

			cleanupSandboxes(os.Stdout, list.Items, time.Now(), flags, func(name string) error {
				return manager.DeleteSandbox(ctx, rootFlags.Namespace, name)
			})
			return nil
		},
	}

	cmd.Flags().DurationVar(&flags.OlderThan, "older-than", 24*time.Hour, "Delete sandboxes older than this duration")
	cmd.Flags().BoolVar(&flags.Overseer, "overseer", false, "Include overseer sandboxes in cleanup")
	cmd.Flags().BoolVar(&flags.DryRun, "dry-run", false, "List the sandboxes that would be deleted, and delete nothing")

	return cmd
}

// cleanupSandboxes deletes, with deleteSandbox, the sandboxes in items older
// than flags.OlderThan - an overseer's own only with flags.Overseer - and
// says so on out. With flags.DryRun it deletes nothing, and says which it
// would.
func cleanupSandboxes(out io.Writer, items []unstructured.Unstructured, now time.Time, flags CleanupFlags, deleteSandbox func(name string) error) {
	count := 0
	for _, item := range items {
		name := item.GetName()
		if !flags.Overseer && isOverseerSandbox(item) {
			continue
		}
		age := now.Sub(item.GetCreationTimestamp().Time)
		if age <= flags.OlderThan {
			continue
		}
		if flags.DryRun {
			fmt.Fprintf(out, "Would delete sandbox '%s' (age: %s)\n", name, age.Round(time.Second))
			count++
			continue
		}
		fmt.Fprintf(out, "Deleting sandbox '%s' (age: %s)...\n", name, age.Round(time.Second))
		if err := deleteSandbox(name); err != nil {
			klog.Errorf("Failed to delete sandbox '%s': %v", name, err)
			continue
		}
		count++
	}

	if flags.DryRun {
		fmt.Fprintf(out, "Would delete %d sandboxes (dry run).\n", count)
		return
	}
	fmt.Fprintf(out, "Successfully deleted %d sandboxes.\n", count)
}

// isOverseerSandbox reports whether item is an overseer's own sandbox, which
// cleanup leaves alone unless asked with --overseer.
func isOverseerSandbox(item unstructured.Unstructured) bool {
	return strings.HasPrefix(item.GetName(), "overseer-") || item.GetLabels()["overseer.gemini.google.com/overseer"] != ""
}
