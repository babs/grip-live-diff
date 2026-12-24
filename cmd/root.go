package cmd

import (
	"errors"
	"os"
	"syscall"

	"github.com/babs/grip-live-diff/internal"
	"github.com/spf13/cobra"
)

var rootCmd = &cobra.Command{
	Use:   "grip-live-diff [file|dir]",
	Short: "Render markdown document as html",
	Args:  cobra.MatchAll(cobra.OnlyValidArgs),
	RunE: func(cmd *cobra.Command, args []string) error {
		browser, _ := cmd.Flags().GetBool("browser")
		host, _ := cmd.Flags().GetString("host")
		port, _ := cmd.Flags().GetInt("port")
		boundingBox, _ := cmd.Flags().GetBool("bounding-box")
		noReload, _ := cmd.Flags().GetBool("no-reload")
		restrictedFiles, _ := cmd.Flags().GetBool("restricted-files")

		var file string // a markdown file, or a directory to serve
		if len(args) == 1 {
			file = args[0]
		}

		parser := internal.NewParser()
		server := internal.NewServer(host, port, boundingBox, browser, !noReload, parser, internal.DefaultSettingsPath())
		server.AllowRestrictedFiles(restrictedFiles)
		server.UseRegistry(internal.DefaultRegistryDir())
		err := server.Serve(file)
		var stopped internal.Stopped
		if errors.As(err, &stopped) {
			// 128+n is what a shell reports for a process killed by signal n, as before the handler.
			os.Exit(128 + int(stopped.Signal.(syscall.Signal)))
		}
		return err
	},
}

func Execute() {
	cmd, err := rootCmd.ExecuteC()
	if err != nil {
		// pending exits 1 when there is nothing to do: a wrong flag must not read as that.
		if cmd == pendingCmd {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func init() {
	rootCmd.Version = Version + "-" + CommitHash
	rootCmd.Flags().BoolP("browser", "b", true, "Open new browser tab")
	rootCmd.Flags().StringP("host", "H", "localhost", "Host to use")
	rootCmd.Flags().IntP("port", "p", 6419, "Port to use")
	rootCmd.Flags().Bool("bounding-box", true, "Add bounding box to HTML")
	rootCmd.Flags().Bool("no-reload", false, "Disable automatic browser reload on file changes")
	rootCmd.Flags().Bool("restricted-files", false, "Allow serving restricted files (0?00 permissions, dotfiles, CVS)")
}
