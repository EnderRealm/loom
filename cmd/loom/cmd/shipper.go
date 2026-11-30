package cmd

import (
	"context"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"loom/transport/shipper"
)

var shipperCmd = &cobra.Command{
	Use:   "shipper",
	Short: "Ship agent session deltas to the loom-receiver",
	Long: `Shipper subcommands:

  loom shipper once     ship any new session bytes and exit
  loom shipper daemon   stay running, ship every interval_seconds or interval_minutes (config.json)
  loom shipper health   show last-sync / pending-session state
  loom shipper hook     ship the transcript a Claude Code Stop hook names on stdin
  loom shipper reconcile-executions <project> <received-root>   reconcile a split registry`,
}

var shipperOnceCmd = &cobra.Command{
	Use:   "once",
	Short: "Ship any new session bytes and exit",
	Run: func(cmd *cobra.Command, args []string) {
		shipper.Once()
	},
}

var shipperReconcileCmd = &cobra.Command{
	Use:   "reconcile-executions <project> <received-root>",
	Short: "Preserve and reconcile split execution staging against local receiver bytes",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return shipper.ReconcileExecutions(args[0], args[1], cmd.OutOrStdout())
	},
}

var shipperDaemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Run the shipper as a long-lived daemon",
	// launchd respawns a refused config every ThrottleInterval, so the log
	// should carry the reason alone.
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return shipper.Daemon(ctx)
	},
}

var shipperHookCmd = &cobra.Command{
	Use:   "hook",
	Short: "Ship the transcript a Claude Code Stop hook names on stdin",
	Long: `Reads a Claude Code Stop hook payload on stdin and ships its transcript to
the receiver at $LOOM_SERVER_URL from offset 0, resuming where the receiver
says it already holds bytes. Sends no bearer token. Always exits 0: exit 2
from a Stop hook would keep the agent from stopping.`,
	Run: func(cmd *cobra.Command, args []string) {
		// The hook's stderr is out of sight in a cloud session, so the log
		// also lands in shipper.log, beside the daemon's launchd capture.
		if err := os.MkdirAll(filepath.Dir(shipperLogPath()), 0o700); err == nil {
			if f, err := os.OpenFile(shipperLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				defer f.Close()
				log.SetOutput(io.MultiWriter(os.Stderr, f))
			}
		}
		if err := shipper.Hook(os.Stdin); err != nil {
			log.Printf("fail stage=hook err=%q", err)
		}
	},
}

var shipperHealthCmd = &cobra.Command{
	Use:   "health",
	Short: "Show last-sync / pending-session state",
	RunE: func(cmd *cobra.Command, args []string) error {
		return shipper.PrintHealth(os.Stdout)
	},
}

func init() {
	shipperCmd.AddCommand(shipperOnceCmd, shipperDaemonCmd, shipperHealthCmd, shipperHookCmd, shipperReconcileCmd)
	rootCmd.AddCommand(shipperCmd)
}
