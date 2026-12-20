package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/maquinista-labs/maquinista/internal/artifact"
	"github.com/spf13/cobra"
)

// artifactCmd — ADR-0012 S-1a publish contract.
//
//	maquinista artifact publish <file> [--agent ID] [--title T] [--slug S]
//
// The default agent is $AGENT_ID so an agent session can publish without
// repeating its own id. Output is one line of human text (or --json).
var artifactCmd = &cobra.Command{
	Use:   "artifact",
	Short: "Publish and inspect agent artifacts (ADR-0012)",
	Long: `Agent-published self-contained HTML artifacts (artifact/v1).

	publish writes the bundle + shareable URL stub and makes it renderable
	in the dashboard viewer. Viewer-first: hosting is a separate,
	disabled-by-default seam (MAQUINISTA_ARTIFACT_HOSTING).`,
}

var (
	artAgent        string
	artTitle        string
	artSlug         string
	artHosting      bool
	artPublicBase   string
	artDir          string
	artJSON         bool
	artListAgent    string
	artListJSON     bool
)

var artifactPublishCmd = &cobra.Command{
	Use:   "publish <file|->",
	Short: "Publish a self-contained HTML bundle",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		html, err := readBundle(args[0])
		if err != nil {
			return err
		}
		agentID := strings.TrimSpace(artAgent)
		if agentID == "" {
			agentID = strings.TrimSpace(os.Getenv("AGENT_ID"))
		}
		hosting := artHosting
		if !cmd.Flags().Changed("hosting") {
			hosting = artifact.HostingEnabledFromEnv()
		}
		publicBase := artPublicBase
		if !cmd.Flags().Changed("public-base") {
			publicBase = strings.TrimSpace(os.Getenv(artifact.EnvArtifactPublicBase))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		a, err := artifact.Publish(ctx, pool, artifact.PublishRequest{
			AgentID:        agentID,
			Title:          artTitle,
			Slug:           artSlug,
			HTML:           html,
			HostingEnabled: hosting,
			PublicBaseURL:  publicBase,
			Dir:            artifactMirrorDir(artDir),
		})
		if err != nil {
			return err
		}
		if artJSON {
			return json.NewEncoder(os.Stdout).Encode(a)
		}
		hostingStatus := "disabled (viewer local-only)"
		if a.HostingEnabled {
			hostingStatus = "enabled"
		}
		fmt.Printf("published %s\nagent     %s\nslug      %s\ntitle     %s\nbytes     %d\nviewer    /api/artifacts/%s/html\nurl stub  %s\nhosting   %s\ncontract  %s\n",
			a.ID, a.AgentID, a.Slug, a.Title, a.Bytes, a.ID, a.URLStub, hostingStatus, a.Contract)
		return nil
	},
}

var artifactListCmd = &cobra.Command{
	Use:   "list",
	Short: "List published artifacts for an agent",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		agentID := strings.TrimSpace(artListAgent)
		if agentID == "" {
			agentID = strings.TrimSpace(os.Getenv("AGENT_ID"))
		}
		if agentID == "" {
			return fmt.Errorf("artifact list: --agent or $AGENT_ID is required")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		rows, err := artifact.List(ctx, pool, agentID)
		if err != nil {
			return err
		}
		if artJSON || artListJSON {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"artifacts": rows})
		}
		if len(rows) == 0 {
			fmt.Printf("no artifacts for %s\n", agentID)
			return nil
		}
		for _, a := range rows {
			fmt.Printf("%s  %-24s %-32s %s\n", a.ID, a.Slug, a.URLStub, a.Title)
		}
		return nil
	},
}

var artifactShowCmd = &cobra.Command{
	Use:   "show <artifact-id>",
	Short: "Show one published artifact",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := connectDB(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		a, err := artifact.Get(ctx, pool, args[0])
		if err != nil {
			return err
		}
		if a == nil {
			return fmt.Errorf("artifact %q not found", args[0])
		}
		return json.NewEncoder(os.Stdout).Encode(a)
	},
}

func readBundle(path string) (string, error) {
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("artifact: read bundle: %w", err)
	}
	return string(b), nil
}

// artifactMirrorDir resolves the optional static mirror (hosting adapter
// input). Explicit --dir / MAQUINISTA_ARTIFACT_DIR wins; otherwise mirror
// under MAQUINISTA_DIR/artifacts only when that base is configured. The DB
// row is always the durable record, so an empty dir skips the mirror.
func artifactMirrorDir(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return expandHome(strings.TrimSpace(explicit))
	}
	if v := strings.TrimSpace(os.Getenv(artifact.EnvArtifactDir)); v != "" {
		return expandHome(v)
	}
	base := strings.TrimSpace(os.Getenv("MAQUINISTA_DIR"))
	if base == "" {
		return "" // DB row is the durable record; no configured mirror root
	}
	return filepath.Join(expandHome(base), "artifacts")
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

func init() {
	artifactPublishCmd.Flags().StringVar(&artAgent, "agent", "", "agent id (defaults to $AGENT_ID)")
	artifactPublishCmd.Flags().StringVar(&artTitle, "title", "", "artifact title (default: Untitled artifact)")
	artifactPublishCmd.Flags().StringVar(&artSlug, "slug", "", "stable update key (default: slugified title)")
	artifactPublishCmd.Flags().BoolVar(&artHosting, "hosting", false, "enable the hosting URL seam (default: off, or MAQUINISTA_ARTIFACT_HOSTING)")
	artifactPublishCmd.Flags().StringVar(&artPublicBase, "public-base", "", "public URL prefix for the hosted stub (default: MAQUINISTA_ARTIFACT_PUBLIC_BASE)")
	artifactPublishCmd.Flags().StringVar(&artDir, "dir", "", "static mirror directory (default: MAQUINISTA_ARTIFACT_DIR or <MAQUINISTA_DIR>/artifacts)")
	artifactPublishCmd.Flags().BoolVar(&artJSON, "json", false, "print the artifact/v1 row as JSON")

	artifactListCmd.Flags().StringVar(&artListAgent, "agent", "", "agent id (defaults to $AGENT_ID)")
	artifactListCmd.Flags().BoolVar(&artListJSON, "json", false, "print JSON")

	artifactCmd.AddCommand(artifactPublishCmd, artifactListCmd, artifactShowCmd)
	rootCmd.AddCommand(artifactCmd)
}
