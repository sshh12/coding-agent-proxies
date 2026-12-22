package plan

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/keystore"
)

const (
	pollEvery = 5 * time.Minute
	pollFloor = time.Minute      // never ask about one account more often, whoever is asking
	pollRetry = time.Minute      // after a network problem
	pollMax   = time.Hour        // longest pause after repeated 429s
	tokenSlop = 30 * time.Second // a token this close to its end is not worth sending
)

// Poll keeps the numbers fresh until ctx ends. It is the only thing that calls the
// usage endpoints, which refuse callers that ask too often.
func (t *Tracker) Poll(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second) // short, so a wake from sleep is noticed
	defer tick.Stop()
	for {
		t.PollDue(ctx)
		t.Save()
		select {
		case <-ctx.Done():
			t.Save()
			return
		case <-tick.C:
		case <-t.wake:
		}
	}
}

// Hurry asks for fresh numbers for one account ("" = all) as soon as the floor allows.
func (t *Tracker) Hurry(id string) {
	t.mu.Lock()
	for _, s := range t.Subs() {
		a := t.acct(s.ID)
		if (id == "" || id == s.ID) && a.Fails == 0 {
			if soon := maxTime(a.LastPoll.Add(pollFloor), t.now().Round(0)); soon.Before(a.NextPoll) {
				a.NextPoll = soon
			}
		}
	}
	t.mu.Unlock()
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// PollDue reads every account whose turn it is, in parallel, and waits for them.
func (t *Tracker) PollDue(ctx context.Context) {
	var wg sync.WaitGroup
	for _, s := range t.Subs() {
		t.mu.Lock()
		a := t.acct(s.ID)
		due := !t.now().Before(a.NextPoll) || a.NextPoll.After(t.now().Add(pollMax+time.Minute)) // set by a wrong clock
		waiting := a.Problem == "signin" || a.Problem == "idle"
		if due {
			a.LastPoll = t.now().Round(0)
			a.NextPoll = a.LastPoll.Add(pollEvery) // claimed: nobody else polls it now
			t.dirty = true
		}
		t.mu.Unlock()
		if !due && !waiting {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.poll(ctx, s, due)
		}()
	}
	wg.Wait()
}

// poll reads one account. Without due it only checks whether a missing or expired login
// has come back, which costs one file read.
func (t *Tracker) poll(ctx context.Context, s keystore.Subscription, due bool) {
	l, err := ReadLogin(s.Tool, s.Dir)
	now := t.now()
	set := func(problem, note string) {
		t.mu.Lock()
		a := t.acct(s.ID)
		a.Problem, a.Note, a.SignIn = problem, note, l.SignInBefore
		a.setPlan(l.Plan)
		t.mu.Unlock()
	}
	cmd := s.LoginCommand()
	switch {
	case errors.Is(err, ErrNoLogin):
		set("signin", "Not signed in. Run "+cmd+" and sign in.")
		return
	case errors.Is(err, ErrAPIKey):
		set("apikey", "Signed in with an API key: no plan limits.")
		return
	case err != nil:
		set("error", "Couldn't read the login file. Trying again.")
		return
	case !l.SignInBefore.IsZero() && now.After(l.SignInBefore):
		set("signin", "The login has ended. Run "+cmd+" and sign in.")
		return
	case !l.Expires.IsZero() && now.Add(tokenSlop).After(l.Expires):
		set("idle", "Not used lately. Open "+cmd+" once to update these numbers.")
		return
	}
	if !due { // the login is back: read the numbers right away, unless we are told to wait
		t.mu.Lock()
		a := t.acct(s.ID)
		ok := a.Fails == 0
		if ok {
			a.LastPoll = now.Round(0)
			a.NextPoll = a.LastPoll.Add(pollEvery)
		}
		a.Problem, a.Note = "", ""
		t.mu.Unlock()
		if !ok {
			return
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, err := Fetch(cctx, t.Client, t.Ends, s.Tool, l)
	if err == nil {
		t.Apply(s.ID, r)
		note := ""
		if !l.SignInBefore.IsZero() && l.SignInBefore.Sub(now) < 3*24*time.Hour {
			note = "This login ends " + When(l.SignInBefore, now) + ". Sign in again with " + cmd + " before then."
		}
		set("", note)
		t.mu.Lock()
		t.acct(s.ID).Fails = 0
		t.mu.Unlock()
		return
	}
	if ctx.Err() != nil {
		return
	}
	var he *HTTPError
	wait, note := pollRetry, "Can't reach the server. Trying again."
	t.mu.Lock()
	a := t.acct(s.ID)
	a.Fails++
	fails := a.Fails
	t.mu.Unlock()
	if errors.As(err, &he) {
		note = fmt.Sprintf("Couldn't read usage (HTTP %d). Trying again.", he.Status)
		wait = pollEvery
		if he.Status == http.StatusTooManyRequests {
			// Retry-After can be 0 here, so it only ever lengthens the pause.
			note = "The usage page is busy. Trying again later."
			wait = min(max(he.RetryAfter, pollEvery<<min(fails-1, 4)), pollMax)
		}
	}
	log.Printf("plan: %s: usage: %v (next try in %s)", s.ID, err, wait.Round(time.Second))
	set("error", note)
	t.mu.Lock()
	a = t.acct(s.ID)
	a.NextPoll = now.Add(wait).Round(0)
	t.dirty = true
	t.mu.Unlock()
}
