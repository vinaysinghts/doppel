// Command dupfind reports files with identical content under a directory.
//
//	dupfind [-min-size N] [-json] <dir>
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/vinaysinghts/doppel/internal/dupes"
	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is separated from main so it can be tested without exiting the process.
func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("dupfind", flag.ContinueOnError)
	fl.SetOutput(stderr)
	minSize := fl.Int64("min-size", 1, "skip files smaller than this many bytes")
	asJSON := fl.Bool("json", false, "print results as JSON")
	verbose := fl.Bool("v", false, "print per-file errors")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: dupfind [-min-size N] [-json] [-v] <dir>")
		return 2
	}
	root := fl.Arg(0)

	start := time.Now()
	sc, err := scan.Walk(root, scan.Options{MinSize: *minSize})
	if err != nil {
		fmt.Fprintf(stderr, "dupfind: %v\n", err)
		return 1
	}
	scanDur := time.Since(start)

	res := dupes.Find(sc.Files, hashing.File)
	total := time.Since(start)

	errs := append(sc.Errors, res.Errors...)
	if *verbose {
		for _, e := range errs {
			fmt.Fprintf(stderr, "skipped: %v\n", e)
		}
		for _, h := range sc.Hardlinks {
			fmt.Fprintf(stderr, "hardlink ignored: %s\n", h)
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(struct {
			Groups    []dupes.Group `json:"groups"`
			Stats     dupes.Stats   `json:"stats"`
			Skipped   int           `json:"skipped"`
			Hardlinks int           `json:"hardlinks_ignored"`
			Millis    int64         `json:"millis"`
		}{res.Groups, res.Stats, len(errs), len(sc.Hardlinks), total.Milliseconds()})
		return 0
	}

	for _, g := range res.Groups {
		fmt.Fprintf(stdout, "%d copies, %s each, %s wasted  [%s]\n",
			len(g.Paths), human(g.Size), human(g.Wasted()), g.Hash[:12])
		for _, p := range g.Paths {
			fmt.Fprintf(stdout, "  %s\n", p)
		}
	}
	s := res.Stats
	fmt.Fprintf(stdout, "\n%d files scanned, %d size-matched candidates, %d hashed (%s read)\n",
		s.FilesScanned, s.Candidates, s.Hashed, human(s.BytesHashed))
	fmt.Fprintf(stdout, "%d duplicate groups, %s recoverable\n", s.Groups, human(s.WastedBytes))
	fmt.Fprintf(stdout, "walk %v, total %v, %d skipped, %d hardlinks ignored\n",
		scanDur.Round(time.Millisecond), total.Round(time.Millisecond), len(errs), len(sc.Hardlinks))
	return 0
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
