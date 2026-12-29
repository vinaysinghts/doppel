package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/vinaysinghts/doppel/internal/clients"
)

// The two endpoints an agent works with. Which client it is comes from its
// token, never from what it says.

const maxReport = 16 << 20

func (s *Server) agent(w http.ResponseWriter, r *http.Request, in any, fn func(me string) (any, error)) {
	me := clients.Name(r.Context())
	if me == "" || s.Clients == nil {
		replyErr(w, fail(http.StatusForbidden, "not_a_client", "this is for agents, with the token of a client"))
		return
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxReport)).Decode(in); err != nil {
		replyErr(w, badRequest("%v", err))
		return
	}
	io.Copy(io.Discard, r.Body) // only after the end of the body does Go notice that a client hangs up
	out, err := fn(me)
	switch {
	case errors.Is(err, clients.ErrUnknown), errors.Is(err, clients.ErrNoTask):
		replyErr(w, fail(http.StatusNotFound, "no_task", "%v", err))
	case err != nil:
		replyErr(w, err)
	default:
		reply(w, 200, out)
	}
}

// nextTask answers when there is something to do, or after a while without.
func (s *Server) nextTask(w http.ResponseWriter, r *http.Request) {
	var q clients.Question
	s.agent(w, r, &q, func(me string) (any, error) {
		t, ok, err := s.Clients.Poll(r.Context(), me, q)
		if !ok {
			return map[string]any{"client": me, "task": nil}, err
		}
		return map[string]any{"client": me, "task": t}, err
	})
}

func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	var news clients.Report
	s.agent(w, r, &news, func(me string) (any, error) {
		stop, err := s.Clients.Report(r.Context(), me, r.PathValue("task"), news)
		return map[string]bool{"stop": stop}, err
	})
}
