package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/shaul/mesh/internal/release"
	"github.com/spf13/cobra"
)

func versionCommand() *cobra.Command {
	var structured, licenses bool
	command := &cobra.Command{Use: "version", Short: "Show the executing Mesh build", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if licenses {
				return writeBundledBrotliNotice(cmd.OutOrStdout())
			}
			build := release.Metadata()
			if structured {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(release.Current())
			}
			version := build.Version
			if version == "" {
				version = "development"
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "mesh %s %s %s\n", version, build.Commit, build.Platform.String()); err != nil {
				return fmt.Errorf("print Mesh version: %w", err)
			}
			return nil
		},
	}
	command.Flags().BoolVar(&structured, "json", false, "write build metadata as JSON")
	command.Flags().BoolVar(&licenses, "licenses", false, "print the bundled Brotli notice")
	command.MarkFlagsMutuallyExclusive("json", "licenses")
	return command
}

func writeBundledBrotliNotice(output io.Writer) error {
	_, err := io.WriteString(output, release.BrotliNotice())
	if err != nil {
		return fmt.Errorf("write bundled Brotli notice: %w", err)
	}
	return nil
}
