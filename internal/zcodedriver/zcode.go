// Package zcodedriver is the ZCode side of crew-zcode. ZCode (Z.AI's coding
// agent, desktop app and CLI) has no inbox another process can post into, and
// nothing outside it can start a turn, so crew mail reaches it through its
// hooks over a spool (package hookspool).
package zcodedriver

import (
	"context"
	"time"

	"crew-services/internal/hookspool"
)

// Kinds of spooled mail, from the sender's activation policy.
const (
	KindNextTurn = hookspool.KindNextTurn
	KindNextStep = hookspool.KindNextStep
	KindNoWake   = hookspool.KindNoWake
)

type (
	SessionRecord = hookspool.SessionRecord
	Spooled       = hookspool.Spooled
	HookInput     = hookspool.HookInput
	// ZCode is one user's ZCode seen as a dshdriver.Native.
	ZCode = hookspool.Spool
)

// New reads the record of spooled requests from dir.
func New(dir string, keep time.Duration, now func() time.Time) (*ZCode, error) {
	return hookspool.New(dir, "ZCode", keep, now)
}

var (
	ValidSession = hookspool.ValidSession
	Record       = hookspool.Record
	Take         = hookspool.Take
	Model        = hookspool.Model
)

// Hooks runs crew-zcode's ZCode hooks.
type Hooks struct {
	// Dir is the driver's directory, DriverURL its loopback API and
	// FabricURL the fabric (for the seats a session holds).
	Dir, DriverURL, FabricURL string
	Now                       func() time.Time
	// Client makes the hook's loopback calls; it carries the hook's budget.
	Client hookspool.HTTPClient
}

// Run answers one hook event: "session-start", "prompt", "post-tool" or
// "stop". It never fails: a hook must not break the session.
func (h Hooks) Run(ctx context.Context, event string, in HookInput) []byte {
	return hookspool.Hooks{Dir: h.Dir, DriverURL: h.DriverURL, FabricURL: h.FabricURL, Now: h.Now, Client: h.Client, Intro: SessionContext}.Run(ctx, event, in)
}

// SessionContext is a ZCode session's crew introduction.
func SessionContext(address string, seats []string, person string) string {
	return hookspool.SessionContext("crew-zcode", "ZCode", address, seats, person)
}
