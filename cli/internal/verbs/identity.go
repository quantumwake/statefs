// Namespace identity verbs: create (UUID-default name + scope), find
// (scope containment search), scope (show / enrich), cordon/uncordon
// (write freeze). Delete, restore and the trash listing are trash.go.
package verbs

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
)

// parseScope turns repeated -s key=value flags into a scope map.
func parseScope(pairs []string) (map[string]any, error) {
	scope := map[string]any{}
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("scope %q must be key=value", p)
		}

		scope[k] = v
	}

	return scope, nil
}

func NewCreateCmd() *cobra.Command {
	var (
		name       string
		pairs      []string
		durability string
	)

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a namespace (UUID name by default) with a scope",
		RunE: func(cmd *cobra.Command, _ []string) error {
			scope, err := parseScope(pairs)
			if err != nil {
				return err
			}

			ns, err := Client().CreateNamespaceDurable(cmd.Context(), name, scope, durability)
			if err != nil {
				return err
			}

			fmt.Println(ns)
			return nil
		},
	}

	cmd.Flags().StringVarP(&name, "namespace", "n", "", "explicit name (default: server-minted UUID)")
	cmd.Flags().StringArrayVarP(&pairs, "scope", "s", nil, "scope key=value (repeatable)")
	cmd.Flags().StringVar(&durability, "durability", "", "durability floor: async|sync (RFC-0005 §11)")
	return cmd
}

// NewDurabilityCmd flips a namespace's durability floor.
func NewDurabilityCmd() *cobra.Command {
	var (
		namespace string
		mode      string
	)

	cmd := &cobra.Command{
		Use:   "durability",
		Short: "Set a namespace's durability floor (async|sync)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if namespace == "" || (mode != "async" && mode != "sync") {
				return fmt.Errorf("--namespace and --mode async|sync are required")
			}

			if err := Client().SetDurability(cmd.Context(), namespace, mode); err != nil {
				return err
			}

			fmt.Printf("%s durability floor -> %s\n", namespace, mode)
			return nil
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace (required)")
	cmd.Flags().StringVar(&mode, "mode", "", "async | sync")
	return cmd
}

func NewFindCmd() *cobra.Command {
	var (
		pairs  []string
		name   string
		limit  int
		asJSON bool
	)

	cmd := &cobra.Command{
		Use:   "find",
		Short: "Find namespaces by name (--name, prefix or display name) or scope (-s k=v, containment)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("name") {
				metas, err := Client().FindNamespacesByName(cmd.Context(), name, limit)
				if err != nil {
					return err
				}

				return printMetas(metas, asJSON)
			}

			scope, err := parseScope(pairs)
			if err != nil {
				return err
			}

			metas, err := Client().FindNamespaces(cmd.Context(), scope, limit)
			if err != nil {
				return err
			}

			return printMetas(metas, asJSON)
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "name search: namespace prefix or display name (empty lists the newest)")
	cmd.Flags().StringArrayVarP(&pairs, "scope", "s", nil, "scope key=value (repeatable)")
	cmd.Flags().IntVar(&limit, "limit", 100, "max results")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func NewScopeCmd() *cobra.Command {
	var (
		namespace string
		pairs     []string
	)

	cmd := &cobra.Command{
		Use:   "scope",
		Short: "Show a namespace's identity record, or enrich its scope (-s adds keys)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if namespace == "" {
				return fmt.Errorf("--namespace is required")
			}

			c := Client()
			if len(pairs) > 0 {
				scope, err := parseScope(pairs)
				if err != nil {
					return err
				}

				meta, err := c.EnrichScope(cmd.Context(), namespace, scope)
				if err != nil {
					return err
				}

				return json.NewEncoder(os.Stdout).Encode(meta)
			}

			meta, err := c.NamespaceMetaOf(cmd.Context(), namespace)
			if err != nil {
				return err
			}

			return json.NewEncoder(os.Stdout).Encode(meta)
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace (required)")
	cmd.Flags().StringArrayVarP(&pairs, "scope", "s", nil, "keys to MERGE into the scope (repeatable)")
	return cmd
}

// printMetas renders namespace records: JSON, or one line each.
func printMetas(metas []client.NamespaceMeta, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(metas)
	}

	for _, m := range metas {
		sc, _ := json.Marshal(m.Scope)
		flag := ""
		if m.Cordoned {
			flag = "  [CORDONED]"
		}

		name := ""
		if m.DisplayName != "" {
			name = "  " + m.DisplayName
		}

		fmt.Printf("%s%s  group=%s  scope=%s%s\n", m.Namespace, name, m.NodeID, sc, flag)
	}

	return nil
}

func NewCordonCmd(cordon bool) *cobra.Command {
	use, short := "cordon", "Freeze writes to a namespace (reads untouched)"
	if !cordon {
		use, short = "uncordon", "Thaw a cordoned namespace"
	}

	var namespace string
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := TokenFromSurface(); err != nil {
				return err
			}

			if namespace == "" {
				return fmt.Errorf("--namespace is required")
			}

			if err := Client().Cordon(cmd.Context(), namespace, cordon); err != nil {
				return err
			}

			fmt.Printf("%s %sed\n", namespace, use)
			return nil
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace (required)")
	return cmd
}
