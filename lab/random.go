package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// fault is what a random run may do, in lines, and how often next to the others.
type fault struct {
	weight int
	lines  func(r *rand.Rand) string
}

func pick(r *rand.Rand, from ...string) string { return from[r.IntN(len(from))] }

var faults = []fault{
	{5, func(r *rand.Rand) string { return "kill " + pick(r, "A", "B", "B", "C") }},
	{8, func(r *rand.Rand) string { return "start " + pick(r, "A", "B", "C") }},
	{3, func(r *rand.Rand) string { return "pause " + pick(r, "A", "B", "C") }},
	{5, func(r *rand.Rand) string { return "resume " + pick(r, "A", "B", "C") }},
	{4, func(r *rand.Rand) string { return "hand-over " + pick(r, "A", "B", "C") }},
	{2, func(r *rand.Rand) string { return "drain " + pick(r, "A", "B", "C") }},
	{1, func(r *rand.Rand) string { return "remove " + pick(r, "B", "C") }},
	{3, func(r *rand.Rand) string { return "join " + pick(r, "B", "C") }},
	{3, func(r *rand.Rand) string { return "arbiter " + pick(r, "works", "works", "away", "deaf") }},
	{2, func(r *rand.Rand) string { return fmt.Sprintf("fill %d", 10+r.IntN(70)) }},
	{2, func(r *rand.Rand) string { return "load " + pick(r, "1", "4", "8", "16") }},
	{2, func(r *rand.Rand) string { return "update " + pick(r, "A", "B", "C") }},
	{1, func(r *rand.Rand) string { return "install " + pick(r, "A", "B", "C") }},
	// From two nodes that are well, the one that leads goes while the other lacks commits. This is
	// where one that did not wait for both disks would be lost, and by chance alone it is rare.
	{5, func(r *rand.Rand) string {
		well := "arbiter works\nresume A\nresume B\nstart A\nstart B\nexpect A in-sync within 8s\nexpect B in-sync within 8s\n"
		return well + fmt.Sprintf("pause FOLLOWER\nwait %dms\nkill LEADER\nresume FOLLOWER", r.IntN(1500))
	}},
}

// Random makes a cluster, has anything happen to it for a while, and then lets it recover. In the end
// every node has to be in sync, and the disk of each has to have all that was confirmed. The same seed
// does the same things, but not at the same moments of the servers.
func (l *Lab) Random(ctx context.Context, seed uint64, during time.Duration) error {
	r := rand.New(rand.NewPCG(seed, 1))
	l.one.Lock()
	err := l.forget()
	l.one.Unlock()
	if err != nil {
		return err
	}
	begin := []string{"start A", "load 8", "join B", "expect B in-sync within 20s", "arbiter works", "expect arbiter ready within 20s"}
	if r.IntN(3) == 0 && l.olderCommit != "" {
		begin = append([]string{"version older"}, begin...)
	} else if r.IntN(2) == 0 {
		// The log does not go back to the beginning, so who joins gets a copy.
		begin = append(begin, "fill 120")
	}
	for _, line := range begin {
		if err := l.Do(line); err != nil {
			return err
		}
	}
	all := 0
	for _, f := range faults {
		all += f.weight
	}
	for end := time.Now().Add(during); time.Now().Before(end) && ctx.Err() == nil; {
		n := r.IntN(all)
		for _, f := range faults {
			if n -= f.weight; n < 0 {
				// Many make no sense at the moment, such as starting one that runs.
				l.doAll(f.lines(r))
				break
			}
		}
		if err := l.brokenBy(); err != nil {
			return err
		}
		// Most of what goes wrong does when one thing comes soon after another.
		time.Sleep(time.Duration(r.IntN(pickInt(r, 100, 1000, 4000))) * time.Millisecond)
	}
	return l.recover()
}

// doAll does lines in which LEADER and FOLLOWER are A and B, as they are when the first one comes.
func (l *Lab) doAll(lines string) {
	var names *strings.Replacer
	for line := range strings.SplitSeq(lines, "\n") {
		if names == nil && (strings.Contains(line, "LEADER") || strings.Contains(line, "FOLLOWER")) {
			leader, follower := "A", "B"
			if l.members(context.Background())[2].Role == "leader" {
				leader, follower = follower, leader
			}
			names = strings.NewReplacer("LEADER", leader, "FOLLOWER", follower)
		}
		if names != nil {
			line = names.Replace(line)
		}
		l.Do(line)
	}
}

func pickInt(r *rand.Rand, from ...int) int { return from[r.IntN(len(from))] }

// recover repairs all that a person can, and then everything has to work.
func (l *Lab) recover() error {
	if err := l.Do("arbiter works"); err != nil {
		return err
	}
	for _, n := range l.all() {
		if n.state() != "stopped" {
			if err := l.Do("kill " + n.Name); err != nil {
				return err
			}
		}
		if err := l.Do("install " + n.Name); err != nil {
			return err
		}
	}
	for _, n := range l.all() {
		if n.number() == 0 {
			// It never got to join.
			if err := l.Do("join " + n.Name); err != nil {
				return err
			}
			continue
		}
		if err := l.Do("start " + n.Name); err != nil {
			return err
		}
	}
	if err := l.Do("load 4"); err != nil {
		return err
	}
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		there := l.members(context.Background())
		ready := 0
		for _, n := range l.all() {
			if there[n.number()].State == "in sync" {
				ready++
			}
		}
		if ready == len(l.all()) && len(there) == ready {
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("it does not recover: %v", there)
		}
	}
	lines := []string{"expect commits within 10s", "wait 500ms", "check"}
	for _, n := range l.all() {
		lines = append(lines, "check "+n.Name)
	}
	for _, line := range lines {
		if err := l.Do(line); err != nil {
			return err
		}
	}
	return l.brokenBy()
}

// RandomRounds does one random run after another until the time is over or one fails.
func (l *Lab) RandomRounds(ctx context.Context, seed uint64, whole, round time.Duration, say func(string)) error {
	transfers := 0
	for end := time.Now().Add(whole); time.Now().Before(end) && ctx.Err() == nil; seed++ {
		began := time.Now()
		err := l.Random(ctx, seed, round)
		if ctx.Err() != nil {
			return nil
		}
		transfers += l.bank.count()
		if err != nil {
			for _, e := range l.view().Events {
				say(fmt.Sprintf("%8.2fs %-5s %s", e.At, e.Kind, e.Text))
			}
			return errors.Join(fmt.Errorf("seed %d, files in %s", seed, l.folder), err)
		}
		say(fmt.Sprintf("seed %d passed in %.0f s; %d transfers in all", seed, time.Since(began).Seconds(), transfers))
		// The files of the rounds before would fill the disk.
		l.one.Lock()
		err = errors.Join(l.forget(), l.sweep())
		l.one.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}
