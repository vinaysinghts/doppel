package api

import (
	"encoding/json"
	"net/http"

	"github.com/vinaysinghts/doppel/internal/faults"
	"github.com/vinaysinghts/doppel/internal/practice"
	"github.com/vinaysinghts/doppel/internal/snapshot"
)

// This file lets a test make a store's operations fail while jobs run
// (ADR 0025). It works only on a server started for practice, and only on
// stores that hold nothing but test data.

// practiceStore returns the request's store and the folders backed up to it.
func (s *Server) practiceStore(r *http.Request) (dir string, roots []string, err error) {
	if !s.Practice {
		return "", nil, fail(http.StatusForbidden, "not_practice", "start the server with doppel serve -practice to inject faults")
	}
	if dir, err = s.dir(r); err != nil {
		return "", nil, err
	}
	snaps, err := snapshot.List(dir)
	if err != nil {
		return "", nil, err
	}
	roots, ok := practice.Store(snaps)
	if !ok {
		return "", nil, fail(http.StatusForbidden, "not_practice", "this store doesn't hold only backups of test data, so faults are refused")
	}
	return dir, roots, nil
}

func (s *Server) listFaults(w http.ResponseWriter, r *http.Request) {
	dir, _, err := s.practiceStore(r)
	if err != nil {
		replyErr(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]any{"faults": faults.List(dir), "points": faults.Points})
}

func (s *Server) armFault(w http.ResponseWriter, r *http.Request) {
	dir, roots, err := s.practiceStore(r)
	if err != nil {
		replyErr(w, err)
		return
	}
	q := struct {
		Point   string `json:"point"`
		Action  string `json:"action"`
		DelayMS int    `json:"delay_ms"`
		After   int    `json:"after"`
		Times   *int   `json:"times"`
	}{}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&q); err != nil {
		replyErr(w, fail(http.StatusBadRequest, "bad_request", "%v", err))
		return
	}
	times := 1 // forgetting it must not break a store for good
	if q.Times != nil {
		times = *q.Times
	}
	f, err := faults.Arm(faults.Rule{Point: q.Point, Action: q.Action, DelayMS: q.DelayMS, After: q.After, Times: times,
		Scope: append([]string{dir}, roots...)})
	if err != nil {
		replyErr(w, fail(http.StatusBadRequest, "bad_request", "%v", err))
		return
	}
	reply(w, http.StatusCreated, f)
}

func (s *Server) disarmFaults(w http.ResponseWriter, r *http.Request) {
	dir, _, err := s.practiceStore(r)
	if err != nil {
		replyErr(w, err)
		return
	}
	id := r.PathValue("fault")
	n := faults.Disarm(dir, id)
	if n == 0 && id != "" {
		replyErr(w, fail(http.StatusNotFound, "no_fault", "no fault %q", id))
		return
	}
	reply(w, http.StatusOK, map[string]int{"removed": n})
}
