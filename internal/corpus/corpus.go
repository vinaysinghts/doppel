// Package corpus loads the documents the triage assistant searches: past
// incidents, runbooks and root-cause write-ups, one Markdown file each.
//
// File format:
//
//	# Backup job fails with ENOSPC on the dedupe store
//	kind: incident
//	tags: backup, capacity
//	---
//	Free text: symptoms, logs, root cause, fix.
//
// The title line is required; metadata lines are "key: value" until "---".
package corpus

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Document is one searchable write-up.
type Document struct {
	ID    string            // file name without extension; stable, used by eval sets
	Title string            // from the "# " line
	Meta  map[string]string // key: value lines before "---"
	Body  string            // everything after "---"
}

// Text is what gets indexed: the title counts as part of the content.
func (d Document) Text() string { return d.Title + "\n" + d.Body }

// Load reads every *.md file under dir, sorted by ID for deterministic order.
func Load(dir string) ([]Document, error) {
	var docs []Document
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(path) != ".md" {
			return nil
		}
		doc, err := parseFile(path)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		docs = append(docs, doc)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].ID < docs[j].ID })
	for i := 1; i < len(docs); i++ {
		if docs[i].ID == docs[i-1].ID {
			return nil, fmt.Errorf("duplicate document ID %q", docs[i].ID)
		}
	}
	return docs, nil
}

func parseFile(path string) (Document, error) {
	f, err := os.Open(path)
	if err != nil {
		return Document{}, err
	}
	defer f.Close()

	doc := Document{
		ID:   strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)),
		Meta: map[string]string{},
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20) // long log lines are normal in incidents
	var body strings.Builder
	inBody := false
	for sc.Scan() {
		line := sc.Text()
		switch {
		case inBody:
			body.WriteString(line)
			body.WriteByte('\n')
		case doc.Title == "":
			if !strings.HasPrefix(line, "# ") {
				if strings.TrimSpace(line) == "" {
					continue
				}
				return Document{}, fmt.Errorf("first line must be a \"# Title\", got %q", line)
			}
			doc.Title = strings.TrimSpace(strings.TrimPrefix(line, "# "))
		case strings.TrimSpace(line) == "---":
			inBody = true
		case strings.TrimSpace(line) == "":
		default:
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				return Document{}, fmt.Errorf("metadata line %q: want \"key: value\" (or --- before the body)", line)
			}
			doc.Meta[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	if err := sc.Err(); err != nil {
		return Document{}, err
	}
	if doc.Title == "" {
		return Document{}, fmt.Errorf("missing \"# Title\" line")
	}
	doc.Body = body.String()
	return doc, nil
}
