package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"loom/internal/launchd"
	"loom/internal/updater"
	"loom/transport/receiver"
	"loom/transport/shipper"
)

var uninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Remove all loom launchd agents (state preserved)",
	Long:  "Removes every loom LaunchAgent. With --system (as root) removes the boot-time shipper and updater LaunchDaemons and the sudoers grant instead.",
	RunE: func(cmd *cobra.Command, args []string) error {
		if uninstallSystemFlag {
			return uninstallSystem()
		}
		// The updater removes the retired extractor job itself; this covers a
		// machine that runs no updater.
		labels := []string{shipper.AgentLabel, receiver.AgentLabel, summarizerLabel, updater.ExtractorLabel, updater.AgentLabel}
		for _, label := range labels {
			plistPath, _ := launchd.PlistPath(label)
			if plistPath != "" {
				if _, err := os.Stat(plistPath); err != nil {
					continue
				}
			}
			if err := launchd.Uninstall(label); err != nil {
				fmt.Fprintf(os.Stderr, "warn: uninstall %s: %v\n", label, err)
				continue
			}
			fmt.Printf("removed %s\n", label)
			_ = filepath.Clean(plistPath)
		}
		fmt.Println("state preserved")
		return nil
	},
}

var uninstallSystemFlag bool

func init() {
	uninstallCmd.Flags().BoolVar(&uninstallSystemFlag, "system", false, "remove the boot-time LaunchDaemons and sudoers grant (root)")
	rootCmd.AddCommand(uninstallCmd)
}
