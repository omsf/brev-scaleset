// Command brev-scaleset receives GitHub workflow_job webhooks and provisions
// one Brev instance per queued job.
//
// Webhooks are the fast path, not the truth: deliveries get missed and the
// process can restart mid-provision, so a periodic sweep re-derives the real
// state from brev and GitHub. The instance name carries the job ID, which is
// the key that reconciliation runs on.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v69/github"
)

const (
	// maxBodyBytes caps the request body; GitHub payloads are far smaller.
	maxBodyBytes = 1 << 20

	// brevPrefix names every instance we create, so the sweep can recognise
	// its own and recover the job ID from the name.
	brevPrefix = "brev-job-"

	// provisionBudget is how long an instance gets to boot and register
	// before we call the provisioning failed.
	provisionBudget = 10 * time.Minute

	// sweepInterval is how often we reconcile against brev and GitHub.
	sweepInterval = 5 * time.Minute

	// maxInFlight caps concurrent brev CLI calls, so a burst of queued jobs
	// does not stampede the API.
	maxInFlight = 4

	// runnerVersion is the actions/runner release the startup script fetches.
	runnerVersion = "2.331.0"

	// defaultRunnerGroup is the "Default" runner group.
	defaultRunnerGroup = 1
)

type server struct {
	secret       []byte
	gh           *github.Client
	brev         string // resolved path to the brev binary
	instanceType string
	label        string

	mu sync.Mutex
	// pending holds jobs we are provisioning right now, so a redelivered
	// queued event does not start a second instance.
	pending map[int64]time.Time
	// tracked maps a job ID to its repository for instances we created. It
	// only sharpens the sweep; losing it on restart means the sweep can no
	// longer ask GitHub precise questions about an instance.
	tracked map[int64]string

	sem chan struct{}
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	secret := flag.String("secret", os.Getenv("GITHUB_WEBHOOK_SECRET"), "webhook secret")
	token := flag.String("token", os.Getenv("GITHUB_TOKEN"), "GitHub API token")
	instanceType := flag.String("type", "g5.xlarge", "brev instance type(s), comma separated for fallback")
	label := flag.String("label", "brev", "only jobs with this label get a runner")
	flag.Parse()

	if *secret == "" {
		log.Fatal("missing webhook secret (use -secret or GITHUB_WEBHOOK_SECRET)")
	}

	// Fail fast rather than 500-ing on every webhook.
	brev, err := exec.LookPath("brev")
	if err != nil {
		log.Fatal("brev not found in PATH")
	}

	gh := github.NewClient(nil)
	if *token != "" {
		gh = gh.WithAuthToken(*token)
	}

	s := &server{
		secret:       []byte(*secret),
		gh:           gh,
		brev:         brev,
		instanceType: *instanceType,
		label:        *label,
		pending:      make(map[int64]time.Time),
		tracked:      make(map[int64]string),
		sem:          make(chan struct{}, maxInFlight),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/webhook", s.handleWebhook)

	go s.sweepLoop(context.Background())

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
	job := jobEvent.GetWorkflowJob()

	switch jobEvent.GetAction() {
	case "queued":
		// The job is only eligible for a runner once it is queued, and only
		// if it asked for us. Without this filter we would provision an
		// instance for every ubuntu-latest job in the repo.
		if !slices.Contains(job.Labels, s.label) {
			log.Printf("job %d: ignoring, labels %v do not include %q", job.GetID(), job.Labels, s.label)
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Ack first: brev create takes minutes and GitHub times out at 10s.
		if s.beginProvision(jobEvent) {
			s.spawn(provisionBudget, func(ctx context.Context) { s.provision(ctx, jobEvent) })
		}
		w.WriteHeader(http.StatusAccepted)

	case "in_progress":
		// A runner picked the job up, so provisioning worked. The pending and
		// tracked entries deliberately stay put: they cover the job's whole
		// lifetime, so a redelivered queued event still cannot start a second
		// instance while this one is running.
		log.Printf("job %d: running", job.GetID())
		w.WriteHeader(http.StatusNoContent)

	case "completed":
		s.spawn(provisionBudget, func(ctx context.Context) { s.stopInstance(ctx, job.GetID()) })
		w.WriteHeader(http.StatusNoContent)

	default:
		// "waiting" means protection rules are holding the job, so no runner
		// would help; anything else is not ours. Only "queued" means the job
		// can be taken right now.
		w.WriteHeader(http.StatusNoContent)
	}
}

// spawn runs fn off the request goroutine, capped by the semaphore. The
// request context is unusable here: it dies as soon as the response is
// written, which is before the CLI call even starts.
func (s *server) spawn(timeout time.Duration, fn func(ctx context.Context)) {
	go func() {
		s.sem <- struct{}{}
		defer func() { <-s.sem }()

		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		fn(ctx)
	}()
}

// beginProvision reports whether this job needs provisioning. GitHub redelivers
// on any non-2xx, so the same queued event can arrive twice; only the first
// one provisions.
func (s *server) beginProvision(ev *github.WorkflowJobEvent) bool {
	id := ev.GetWorkflowJob().GetID()

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pending[id]; ok {
		return false
	}
	s.pending[id] = time.Now()
	s.tracked[id] = ev.GetRepo().GetFullName()
	return true
}

// forgetJob drops all local knowledge of a job once its instance is gone.
func (s *server) forgetJob(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, id)
	delete(s.tracked, id)
}

func (s *server) trackedRepo(id int64) (owner, repo string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	full, ok := s.tracked[id]
	if !ok {
		return "", "", false
	}
	owner, repo, ok = strings.Cut(full, "/")
	return owner, repo, ok
}

func (s *server) pendingSnapshot() map[int64]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[int64]time.Time, len(s.pending))
	for id, t := range s.pending {
		out[id] = t
	}
	return out
}

func (s *server) provision(ctx context.Context, ev *github.WorkflowJobEvent) {
	job := ev.GetWorkflowJob()
	id := job.GetID()

	if err := s.startRunner(ctx, ev); err != nil {
		log.Printf("job %d: provisioning failed: %v", id, err)
		s.forgetJob(id)
		owner, repo, _ := strings.Cut(ev.GetRepo().GetFullName(), "/")
		s.reportFailure(ctx, owner, repo, job.GetHeadSHA(), id, err)
		return
	}
	log.Printf("job %d: instance %s up, waiting for it to register", id, instanceName(id))
}

// startRunner gets a one-shot credential from GitHub and hands it to a fresh
// instance, which registers itself and runs exactly one job.
func (s *server) startRunner(ctx context.Context, ev *github.WorkflowJobEvent) error {
	job := ev.GetWorkflowJob()
	owner, repo, ok := strings.Cut(ev.GetRepo().GetFullName(), "/")
	if !ok {
		return fmt.Errorf("bad repository name %q", ev.GetRepo().GetFullName())
	}
	name := instanceName(job.GetID())

	// A JIT runner advertises the labels we give it and matches any job whose
	// runs-on is a subset of them, so passing the job's own labels guarantees
	// it can pick this job up.
	jit, _, err := s.gh.Actions.GenerateRepoJITConfig(ctx, owner, repo, &github.GenerateJITConfigRequest{
		Name:          name,
		RunnerGroupID: defaultRunnerGroup,
		Labels:        job.Labels,
	})
	if err != nil {
		return fmt.Errorf("generate jit config: %w", err)
	}

	// The JIT blob is a credential, so it travels in a file (0600 by
	// CreateTemp's default) rather than on argv where ps can read it.
	f, err := os.CreateTemp("", "brev-startup-*.sh")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())

	if _, err := f.WriteString(startupScript(jit.GetEncodedJITConfig())); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	return s.brevCreate(ctx, name, f.Name())
}

// startupScript installs the runner and registers it with the JIT config. The
// base64 alphabet needs no shell escaping, so %q is safe here.
func startupScript(jitConfig string) string {
	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
cd /tmp
curl -fsSLO https://github.com/actions/runner/releases/download/v%s/actions-runner-linux-x64-%s.tar.gz
tar xzf actions-runner-linux-x64-%s.tar.gz
./config.sh --jitconfig %q --unattended
./run.sh
`, runnerVersion, runnerVersion, runnerVersion, jitConfig)
}

// reportFailure surfaces provisioning failures on the commit, since there is
// no API to set a workflow job's own status -- that belongs to the runner.
func (s *server) reportFailure(ctx context.Context, owner, repo, headSHA string, jobID int64, cause error) {
	if owner == "" || repo == "" || headSHA == "" {
		return
	}

	// status "completed" requires a conclusion, and a conclusion requires
	// completed_at.
	_, _, err := s.gh.Checks.CreateCheckRun(ctx, owner, repo, github.CreateCheckRunOptions{
		Name:        "brev runner",
		HeadSHA:     headSHA,
		Status:      github.Ptr("completed"),
		Conclusion:  github.Ptr("timed_out"),
		CompletedAt: &github.Timestamp{Time: time.Now()},
		Output: &github.CheckRunOutput{
			Title:   github.Ptr("Could not provision a runner"),
			Summary: github.Ptr(cause.Error()),
		},
	})
	if err != nil {
		log.Printf("job %d: check run: %v", jobID, err)
	}
}

func (s *server) stopInstance(ctx context.Context, id int64) {
	name := instanceName(id)
	if err := s.brevStop(ctx, name); err != nil {
		log.Printf("job %d: stop %s: %v", id, name, err)
		return
	}
	log.Printf("job %d: stopped %s", id, name)
	s.forgetJob(id)
}

func (s *server) sweepLoop(ctx context.Context) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweep(ctx)
		}
	}
}

// sweep is the correctness path. It stops instances whose job is over and
// reports provisioning that never produced a runner.
func (s *server) sweep(ctx context.Context) {
	names, err := s.brevInstances(ctx)
	if err != nil {
		log.Printf("sweep: %v", err)
		return
	}

	pending := s.pendingSnapshot()

	for _, name := range names {
		id, ok := jobIDFromName(name)
		if !ok {
			continue
		}

		owner, repo, tracked := s.trackedRepo(id)
		if !tracked {
			// We restarted, or someone created this by hand. Without the repo
			// we cannot ask GitHub about the job, and guessing risks stopping
			// a live one, so make noise instead.
			log.Printf("sweep: %s is not tracked, leaving it alone", name)
			continue
		}

		job, _, err := s.gh.Actions.GetWorkflowJobByID(ctx, owner, repo, id)
		if err != nil {
			log.Printf("sweep: job %d: %v", id, err)
			continue
		}

		switch job.GetStatus() {
		case "in_progress":
			// Working, nothing to do.

		case "queued":
			// Either the runner has not registered yet, or it never will.
			started, ok := pending[id]
			if !ok || time.Since(started) < provisionBudget {
				continue
			}
			log.Printf("sweep: job %d still queued after %s, giving up", id, provisionBudget)
			s.reportFailure(ctx, owner, repo, job.GetHeadSHA(), id,
				fmt.Errorf("no runner registered within %s", provisionBudget))
			s.stopInstance(ctx, id)

		default:
			log.Printf("sweep: job %d is %s, stopping %s", id, job.GetStatus(), name)
			s.stopInstance(ctx, id)
		}
	}
}

// brevInstances lists our instances. Piped stdout is instance names, one per
// line, which is what makes the name usable as a key.
func (s *server) brevInstances(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, s.brev, "ls").Output()
	if err != nil {
		return nil, fmt.Errorf("brev ls: %w", err)
	}

	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if name := strings.TrimSpace(line); strings.HasPrefix(name, brevPrefix) {
			names = append(names, name)
		}
	}
	return names, nil
}

func (s *server) brevCreate(ctx context.Context, name, scriptPath string) error {
	cmd := exec.CommandContext(ctx, s.brev, "create", name,
		"--startup-script", "@"+scriptPath,
		"--type", s.instanceType,
		"--jupyter=false",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("brev create: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *server) brevStop(ctx context.Context, name string) error {
	if out, err := exec.CommandContext(ctx, s.brev, "stop", name).CombinedOutput(); err != nil {
		return fmt.Errorf("brev stop: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func instanceName(jobID int64) string {
	return brevPrefix + strconv.FormatInt(jobID, 10)
}

func jobIDFromName(name string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimPrefix(name, brevPrefix), 10, 64)
	return id, err == nil
}
