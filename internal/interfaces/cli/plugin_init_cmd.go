package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func newPluginInitCommand() *cobra.Command {
	var flags pluginInitFlags

	cmd := &cobra.Command{
		Use:   "init <name>",
		Short: "Scaffold an AWF plugin repository",
		Long:  pluginInitLongDescription(),
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			options, err := parsePluginInitOptions(args, flags)
			if err != nil {
				return err
			}

			if err := generatePluginRepository(cmd.Context(), options, cmd.OutOrStdout()); err != nil {
				return err
			}

			return ensurePluginInitGoFlags()
		},
	}

	cmd.Flags().StringArrayVar(
		&flags.kind,
		"kind",
		nil,
		fmt.Sprintf("plugin scaffold kind (supported: %s)", pluginInitSupportedKindsForHelp()),
	)
	cmd.Flags().StringVar(&flags.output, "output", "", "output directory")
	cmd.Flags().BoolVar(&flags.force, "force", false, "overwrite an existing output directory")

	return cmd
}

func pluginInitLongDescription() string {
	var description strings.Builder
	description.WriteString("Scaffold an AWF plugin repository.\n\nSupported kinds:")

	for index := range pluginInitTemplateRegistry {
		entry := pluginInitTemplateRegistry[index]
		description.WriteString("\n  ")
		description.WriteString(entry.kind)
		if padding := 16 - len(entry.kind); padding > 0 {
			description.WriteString(strings.Repeat(" ", padding))
		}
		description.WriteString(pluginInitKindDescription(entry.kind))
	}

	return description.String()
}

func pluginInitSupportedKindsForHelp() string {
	kinds := make([]string, 0, len(pluginInitTemplateRegistry))
	for index := range pluginInitTemplateRegistry {
		kinds = append(kinds, pluginInitTemplateRegistry[index].kind)
	}

	return strings.Join(kinds, ", ")
}

func pluginInitKindDescription(kind string) string {
	switch kind {
	case pluginInitKindOperation:
		return "Generate an operation plugin scaffold."
	case pluginInitKindCanonicalPort:
		return "Generate a backend-neutral canonical-port plugin scaffold."
	default:
		return "Generate a plugin scaffold."
	}
}
