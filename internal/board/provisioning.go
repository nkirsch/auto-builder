package board

import (
	"context"
	"net/http"
)

// Provisioning is a hub app's setup progress, shown atop its board until
// the app is ready.
type Provisioning struct {
	Status string // pending (waiting for approval), provisioning, securing or failed
	Error  string
	Steps  []ProvisionStep
}

// ProvisionStep is one setup step: State is pending, running, done or failed.
type ProvisionStep struct {
	Name, State, Error string
}

// Percent is the share of steps done, for the progress bar.
func (p *Provisioning) Percent() int {
	if len(p.Steps) == 0 {
		return 0
	}
	done := 0
	for _, s := range p.Steps {
		if s.State == "done" {
			done++
		}
	}
	return done * 100 / len(p.Steps)
}

// Stage is one of the three steps a new app goes through, as its creator
// sees them: State is done, current, failed or todo.
type Stage struct {
	Name, State string
}

// Stages is the app's place in Approval → Setup → Live.
func (p *Provisioning) Stages() []Stage {
	approval, setup := "done", "current"
	switch p.Status {
	case "pending":
		approval, setup = "current", "todo"
	case "failed":
		setup = "failed"
	}
	return []Stage{{"Approval", approval}, {"Setup", setup}, {"Live", "todo"}}
}

// runsHeld says why runs can't start while the app is set up: "" on a
// single board, once the app is live (securing included), or with no setup.
func (p *Provisioning) runsHeld() string {
	if p == nil {
		return ""
	}
	switch p.Status {
	case "pending":
		return "Runs start once a platform admin approves this app"
	case "provisioning":
		return "Runs start once this app is set up"
	case "failed":
		return "Runs start once this app's setup succeeds"
	}
	return ""
}

// provisioning is the app's setup progress, or nil once it's ready (or on a
// single board).
func (b *Board) provisioning(ctx context.Context) *Provisioning {
	if b.Provisioning == nil {
		return nil
	}
	return b.Provisioning(ctx)
}

// reprovision re-runs a failed setup for the board's admins.
func (b *Board) reprovision(w http.ResponseWriter, r *http.Request) {
	if b.Reprovision == nil {
		http.NotFound(w, r)
		return
	}
	if err := b.Reprovision(r.Context()); err != nil {
		redirect(w, r, "/", "Provisioning didn't start: "+err.Error())
		return
	}
	redirect(w, r, "/", "Provisioning again")
}
