package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
	"github.com/vinaysinghts/doppel/internal/units"
	"github.com/vinaysinghts/doppel/internal/zips"
)

// checkZips prints which zips are fully covered by files outside them. It
// never deletes: the names, folders and dates inside may still matter.
func checkZips(ctx context.Context, root string, algo hashing.Algorithm, workers int, asJSON, verbose bool, stdout, stderr io.Writer) int {
	start := time.Now()
	sc, err := scan.Walk(root, scan.Options{}) // empty files count too
	if err != nil {
		fmt.Fprintf(stderr, "dupfind: %v\n", err)
		return 1
	}
	res, err := zips.Check(ctx, sc.Files, algo, workers)
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(stderr, "dupfind: interrupted; no result, because a partial check can't say a zip is covered")
		return 130
	}
	if err != nil {
		fmt.Fprintf(stderr, "dupfind: %v\n", err)
		return 1
	}
	errs := append(sc.Errors, res.Errors...)
	if verbose {
		for _, e := range errs {
			fmt.Fprintf(stderr, "skipped: %v\n", e)
		}
	}
	var covered, partial, unknown []zips.Zip
	var free int64
	for _, z := range res.Zips {
		switch {
		case z.Covered():
			covered = append(covered, z)
			free += z.Size
		case z.Problem != "":
			unknown = append(unknown, z)
		default:
			partial = append(partial, z)
		}
	}
	if asJSON {
		type row struct {
			zips.Zip
			Covered bool `json:"covered"`
		}
		rows := make([]row, 0, len(res.Zips))
		for _, z := range res.Zips {
			rows = append(rows, row{z, z.Covered()})
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(struct {
			Algorithm    hashing.Algorithm `json:"algorithm"`
			Zips         []row             `json:"zips"`
			CoveredBytes int64             `json:"covered_bytes"`
			BytesRead    int64             `json:"bytes_read"`
			Skipped      int               `json:"skipped"`
		}{algo, rows, free, res.BytesRead, len(errs)})
		return 0
	}
	section := func(title string, zs []zips.Zip, detail func(zips.Zip) string) {
		if len(zs) == 0 {
			return
		}
		fmt.Fprintf(stdout, "%s:\n", title)
		for _, z := range zs {
			fmt.Fprintf(stdout, "  %9s  %s  (%s)\n", units.Bytes(z.Size), z.Path, detail(z))
			if verbose {
				for _, m := range z.Missing {
					fmt.Fprintf(stdout, "               only here: %s\n", m)
				}
			}
		}
		fmt.Fprintln(stdout)
	}
	section("covered, every file inside also exists outside", covered, func(z zips.Zip) string {
		return fmt.Sprintf("%d files", z.Files)
	})
	section("NOT covered, keep these", partial, func(z zips.Zip) string {
		return fmt.Sprintf("%d of %d files, %s, not found outside", len(z.Missing), z.Files, units.Bytes(z.MissingBytes))
	})
	section("could not check, keep these", unknown, func(z zips.Zip) string { return z.Problem })
	fmt.Fprintf(stdout, "%d zips: %d covered (%s), %d not covered, %d could not be checked\n",
		len(res.Zips), len(covered), units.Bytes(free), len(partial), len(unknown))
	if len(covered) > 0 {
		fmt.Fprintln(stdout, "compared by content only: file names, folders and dates inside a zip may differ from the copies outside")
	}
	fmt.Fprintf(stdout, "read %s in %s, hash %s, %d files skipped\n",
		units.Bytes(res.BytesRead), time.Since(start).Round(time.Millisecond), algo, len(errs))
	return 0
}
