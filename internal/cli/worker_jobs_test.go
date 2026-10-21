package cli

import (
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

func TestWorkerEntrypointsScheduleSameJobs(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	for _, emailEnabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "email disabled", true: "email enabled"}[emailEnabled], func(t *testing.T) {
			cfg := &config.Config{}
			cfg.EmailIn.Enabled = emailEnabled
			ticketSvc := tickets.New(cfg, nil, logger)

			serveNames := scheduledJobNames(serveWorkerJobList(cfg, nil, logger, ticketSvc))
			commandNames := scheduledJobNames(commandWorkerJobList(cfg, nil, logger, ticketSvc))
			if !slices.Equal(serveNames, commandNames) {
				t.Fatalf("serve jobs %v differ from worker jobs %v", serveNames, commandNames)
			}

			want := []string{
				"notify.consume",
				"notify.deliver",
				"sla.tick",
				"change.tick",
				"automations.tick",
				"ai.embed",
			}
			if emailEnabled {
				want = append(want, "emailin.poll")
			}
			want = append(want, "idempotency.prune", "audit.purge")
			if !slices.Equal(serveNames, want) {
				t.Fatalf("scheduled jobs = %v, want %v", serveNames, want)
			}
		})
	}
}

func scheduledJobNames(jobs []scheduledJob) []string {
	names := make([]string, 0, len(jobs))
	for _, job := range jobs {
		names = append(names, job.name)
	}
	return names
}
