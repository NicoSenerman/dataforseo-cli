package main

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/spf13/cobra"
)

// logsCmd is the parent of `logs tail|stats`. Help-only when invoked
// without a subcommand — agents grep the help text to discover the
// surface, and a default action would surprise them.
var logsCmd = &cobra.Command{
	Use:   "logs",
	Short: "Inspect the local request log",
	Long: `Inspect the on-disk request log written under ~/.config/dfseo/logs/.

Each request is one JSON line capturing ts, cmd, env, endpoint, cache
state (hit|miss|bypass), credits, latency_ms, status_code, size_bytes
(FR-041). Files rotate at 10MB; up to 5 rotated files are retained.

Subcommands:
  tail   Show the last N entries (default 50).
  stats  Counts by cache hit/miss/bypass + by env, total credits, p50/p95 latency.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	},
}

var (
	logsTailN   int
	logsStatsAs string // local "--as" overrides the global --format scope
)

var logsTailCmd = &cobra.Command{
	Use:   "tail",
	Short: "Print the last N request log entries",
	RunE:  runLogsTail,
}

var logsStatsCmd = &cobra.Command{
	Use:   "stats",
	Short: "Aggregate cache hit/miss/bypass counts, credits, p50/p95 latency",
	RunE:  runLogsStats,
}

func init() {
	logsTailCmd.Flags().IntVarP(&logsTailN, "lines", "n", 50, "number of entries to show")

	// Local flag is named --as to avoid shadowing the global --format.
	logsStatsCmd.Flags().StringVar(&logsStatsAs, "as", "table", "output format: table|json")

	logsCmd.AddCommand(logsTailCmd)
	logsCmd.AddCommand(logsStatsCmd)
	rootCmd.AddCommand(logsCmd)
}

// openLogReader returns a FileWriter rooted at the production log dir.
// Used by tail/stats; never writes — they only call ListFiles.
func openLogReader() (*logs.FileWriter, error) {
	return logs.New()
}

func runLogsTail(cmd *cobra.Command, _ []string) error {
	w, err := openLogReader()
	if err != nil {
		return err
	}
	entries, err := logs.Tail(w.ListFiles(), logsTailN)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(entries) == 0 {
		// Sensible exit for a fresh install: no file yet → friendly
		// note on stderr, exit 0. We deliberately don't error.
		fmt.Fprintln(cmd.ErrOrStderr(), "no request log entries yet")
		return nil
	}
	for _, e := range entries {
		line, merr := e.MarshalLine()
		if merr != nil {
			continue
		}
		fmt.Fprintln(out, string(line))
	}
	return nil
}

func runLogsStats(cmd *cobra.Command, _ []string) error {
	w, err := openLogReader()
	if err != nil {
		return err
	}
	st, err := logs.Aggregate(w.ListFiles())
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if logsStatsAs == "json" {
		data, jerr := json.MarshalIndent(st, "", "  ")
		if jerr != nil {
			return jerr
		}
		fmt.Fprintln(out, string(data))
		return nil
	}
	return writeLogsStatsTable(out, st)
}

func writeLogsStatsTable(w io.Writer, st logs.Stats) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "total\t%d\n", st.Total)
	for _, k := range []logs.CacheState{logs.CacheHit, logs.CacheMiss, logs.CacheBypass} {
		fmt.Fprintf(tw, "cache.%s\t%d\n", k, st.ByCache[k])
	}
	for _, env := range []string{"live", "sandbox"} {
		fmt.Fprintf(tw, "env.%s\t%d\n", env, st.ByEnv[env])
	}
	fmt.Fprintf(tw, "credits_total\t%g\n", st.TotalCredits)
	fmt.Fprintf(tw, "latency_p50_ms\t%d\n", st.LatencyP50)
	fmt.Fprintf(tw, "latency_p95_ms\t%d\n", st.LatencyP95)
	if !st.Earliest.IsZero() {
		fmt.Fprintf(tw, "earliest\t%s\n", logs.FormatTS(st.Earliest))
		fmt.Fprintf(tw, "latest\t%s\n", logs.FormatTS(st.Latest))
	}
	return tw.Flush()
}
