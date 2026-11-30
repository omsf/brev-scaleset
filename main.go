// Command brev-scaleset receives GitHub "workflow_job" webhooks and starts a
// runner for each queued job.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"

	"github.com/google/go-github/v69/github"
)

// maxBodyBytes caps the request body; GitHub payloads are far smaller.
const maxBodyBytes = 1 << 20

type server struct {
	secret []byte
	gh     *github.Client
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	secret := flag.String("secret", os.Getenv("GITHUB_WEBHOOK_SECRET"), "webhook secret")
	token := flag.String("token", os.Getenv("GITHUB_TOKEN"), "GitHub API token")
	flag.Parse()

	if *secret == "" {
		log.Fatal("missing webhook secret (use -secret or GITHUB_WEBHOOK_SECRET)")
	}

	// The token is only needed once startRunner talks to the API.
	gh := github.NewClient(nil)
	if *token != "" {
		gh = gh.WithAuthToken(*token)
	}

	s := &server{secret: []byte(*secret), gh: gh}

	mux := http.NewServeMux()
	mux.HandleFunc("/webhook", s.handleWebhook)

	log.Printf("listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

func (s *server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// ValidatePayload reads the whole body without a size limit, so cap it
	// here before handing the request over.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	// Validates the X-Hub-Signature-256 header against the secret.
	payload, err := github.ValidatePayload(r, s.secret)
	if err != nil {
		log.Printf("rejecting webhook: %v", err)
		http.Error(w, "invalid payload", http.StatusUnauthorized)
		return
	}

	event, err := github.ParseWebHook(github.WebHookType(r), payload)
	if err != nil {
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}

	jobEvent, ok := event.(*github.WorkflowJobEvent)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// GitHub sends queued first, then in_progress once a runner picks it up.
	if jobEvent.GetAction() != "queued" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// NOTE: GitHub redelivers the webhook on any non-2xx response, so a
	// failing startRunner will retry. Once it does real work, key on
	// workflow_job.id so a retry does not start a second runner.
	if err := s.startRunner(r.Context(), jobEvent); err != nil {
		log.Printf("job %d: %v", jobEvent.GetWorkflowJob().GetID(), err)
		http.Error(w, "could not start runner", http.StatusInternalServerError)
		return
	}

	// NOTE: 202 is optimistic -- it only means the request was accepted, not
	// that a runner came up. Nothing here reports a failed provisioning.
	w.WriteHeader(http.StatusAccepted)
}

// startRunner provisions a runner for a queued job. TODO: replace with the
// real implementation, e.g. generate a JIT runner config and launch an
// instance:
//
//	cfg, _, err := s.gh.Actions.GenerateJITRunnerConfig(ctx, owner, repo, opts)
func (s *server) startRunner(ctx context.Context, ev *github.WorkflowJobEvent) error {
	job := ev.GetWorkflowJob()
	log.Printf("queued job %d in %s (labels: %v)", job.GetID(), ev.GetRepo().GetFullName(), job.Labels)
	return nil
}
