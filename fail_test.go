package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/go-github/v69/github"
)

// A job that no runner will pick up has to be cancelled. Its status belongs to
// the runner, so there is no API to fail it, and nothing else clears it -- it
// would sit queued forever.
func TestFailJobCancelsRunAndReports(t *testing.T) {
	var (
		cancelled string
		checkBody string
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/actions/runs/42/cancel", func(w http.ResponseWriter, r *http.Request) {
		cancelled = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("/repos/acme/widgets/check-runs", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read check run body: %v", err)
		}
		checkBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":1}`)
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	base, err := url.Parse(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	client := github.NewClient(nil)
	client.BaseURL = base

	s := &server{gh: client}
	job := &github.WorkflowJob{
		ID:      github.Ptr(int64(7)),
		RunID:   github.Ptr(int64(42)),
		HeadSHA: github.Ptr("abc123"),
	}

	s.failJob(context.Background(), "acme", "widgets", job, errors.New("brev create failed"))

	if want := "POST /repos/acme/widgets/actions/runs/42/cancel"; cancelled != want {
		t.Errorf("cancel request = %q, want %q", cancelled, want)
	}
	if checkBody == "" {
		t.Fatal("no check run was created")
	}
	if !strings.Contains(checkBody, "timed_out") {
		t.Errorf("check run body = %s, want a timed_out conclusion", checkBody)
	}
	if !strings.Contains(checkBody, "abc123") {
		t.Errorf("check run body = %s, want it on head sha abc123", checkBody)
	}
}

// A payload without run_id should not produce a nonsense cancel request.
func TestCancelRunWithoutRunID(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %s", r.URL.Path)
	}))
	defer ts.Close()

	base, err := url.Parse(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	client := github.NewClient(nil)
	client.BaseURL = base

	s := &server{gh: client}
	s.cancelRun(context.Background(), "acme", "widgets", &github.WorkflowJob{
		ID: github.Ptr(int64(7)),
	})
}
