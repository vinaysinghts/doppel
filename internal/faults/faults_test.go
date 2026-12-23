package faults

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
)

func arm(t *testing.T, r Rule) Rule {
	t.Helper()
	r, err := Arm(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Disarm(r.Scope[0], r.ID) })
	return r
}

func TestAfterTimesAndScope(t *testing.T) {
	arm(t, Rule{Point: LogWrite, Action: Error, After: 2, Times: 2, Scope: []string{"/p/store"}})
	got := ""
	for range 6 {
		if Hit(LogWrite, "/p/store/log") != nil {
			got += "x"
		} else {
			got += "."
		}
		if Hit(LogWrite, "/p/store2/log") != nil || Hit(LogWrite, "/p") != nil || Hit(LogSync, "/p/store/log") != nil {
			t.Fatal("hit something out of scope")
		}
	}
	if got != "..xx.." {
		t.Fatalf("fired %s", got)
	}
	if l := List("/p/store"); len(l) != 1 || l[0].Hits != 6 || l[0].Fired != 2 {
		t.Fatalf("list %+v", l)
	}
	if Disarm("/p/store2", "") != 0 || Disarm("/p/store", "") != 1 || armed.Load() != 0 {
		t.Fatal("disarm")
	}
}

func TestActions(t *testing.T) {
	const d = "/p/actions"
	killed := false
	defer func(f func()) { exit = f }(exit)
	exit = func() { killed = true }
	arm(t, Rule{Point: LogWrite, Action: Error, Times: 1, Scope: []string{d}})
	arm(t, Rule{Point: LogSync, Action: Error, Scope: []string{d}})
	arm(t, Rule{Point: LogRead, Action: Flip, Scope: []string{d}})
	arm(t, Rule{Point: SnapshotSave, Action: Kill, Scope: []string{d}})
	arm(t, Rule{Point: Checkpoint, Action: Delay, DelayMS: 30, Scope: []string{d}})
	if err := Hit(LogWrite, d); !errors.Is(err, syscall.ENOSPC) {
		t.Error(err)
	}
	if err := Hit(LogSync, d); !errors.Is(err, syscall.EIO) {
		t.Error(err)
	}
	if err := Hit(LogRead, d); err != ErrFlip {
		t.Error(err)
	}
	if Hit(SnapshotSave, d); !killed {
		t.Error("not killed")
	}
	if t0 := time.Now(); Hit(Checkpoint, d) != nil || time.Since(t0) < 30*time.Millisecond {
		t.Error("no delay")
	}
	if _, err := Reader(strings.NewReader("x"), LogSync, d).Read(make([]byte, 1)); !errors.Is(err, syscall.EIO) {
		t.Error(err)
	}
}

func TestArmRefuses(t *testing.T) {
	ok := []string{"/p"}
	for _, r := range []Rule{
		{Point: "nowhere", Action: Error, Scope: ok},
		{Point: LogSync, Action: Torn, Scope: ok},
		{Point: LogSync, Action: Error},
		{Point: LogSync, Action: Delay, Scope: ok},
		{Point: LogSync, Action: Error, DelayMS: 5, Scope: ok},
		{Point: LogSync, Action: Delay, DelayMS: 1 << 30, Scope: ok},
		{Point: LogSync, Action: Error, After: -1, Scope: ok},
	} {
		if _, err := Arm(r); err == nil {
			t.Errorf("armed %+v", r)
			Disarm("/p", "")
		}
	}
}

func BenchmarkHitNothingArmed(b *testing.B) {
	for b.Loop() {
		Hit(LogWrite, "/some/store/log")
	}
}
