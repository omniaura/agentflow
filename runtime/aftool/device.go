package aftool

import (
	"context"
	"time"
)

// DeviceAction identifies one immutable invocation. Arguments contain references
// only. Account and ID together identify a single attempt across all devices.
// A change to the action requires fresh approval.
type DeviceAction struct {
	Account   string
	ID        string
	Tool      string
	Arguments string
	Expires   time.Time
}

// DeviceResult is the entire public result. Neither tool output nor error
// detail crosses the device boundary. Only DeviceWaiting can be polled again.
type DeviceResult string

const (
	DeviceCanceled  DeviceResult = "canceled"
	DeviceWaiting   DeviceResult = "waiting_for_device"
	DeviceRejected  DeviceResult = "rejected"
	DeviceExpired   DeviceResult = "expired"
	DeviceClaimLost DeviceResult = "claim_lost"
	DeviceFailed    DeviceResult = "failed"
	DeviceCompleted DeviceResult = "completed"
)

// DeviceRunner is installed on the trusted device only. The host authenticates
// the account and device independently of the request. Approve checks local
// policy including destination, item and user consent for the exact action.
// Claim must atomically verify approval, account, roster, expiry and unchanged
// action and consume (Account, ID) across devices before returning true.
// A lost acknowledgement requires reconciliation. Never retry a claimed call.
// Execute resolves local references only after the claim and honors ctx.
type DeviceRunner[Args any] struct {
	Approve func(context.Context, DeviceAction) bool
	Claim   func(context.Context, DeviceAction) bool
	Execute func(context.Context, Args) error
}

// RunOnDevice uses the generated tool decoder. A nil runner parks the action.
// There is deliberately no alternative executor or implicit credential input.
func (d *Def[Args]) RunOnDevice(ctx context.Context, account string, action DeviceAction, runner *DeviceRunner[Args]) DeviceResult {
	if d == nil || account == "" || action.Account != account || action.ID == "" || action.Tool == "" || action.Tool != d.Name || action.Expires.IsZero() {
		return DeviceRejected
	}
	ctx, cancel := context.WithDeadline(ctx, action.Expires)
	defer cancel()
	stopped := func() DeviceResult {
		if !time.Now().Before(action.Expires) {
			return DeviceExpired
		}
		if ctx.Err() != nil {
			return DeviceCanceled
		}
		return ""
	}
	if result := stopped(); result != "" {
		return result
	}
	args, err := d.Decode(action.Arguments)
	if err != nil {
		return DeviceRejected
	}
	if result := stopped(); result != "" {
		return result
	}
	if runner == nil {
		return DeviceWaiting
	}
	if runner.Approve == nil || runner.Claim == nil || runner.Execute == nil {
		return DeviceRejected
	}
	if result := stopped(); result != "" {
		return result
	}
	approved := runner.Approve(ctx, action)
	if result := stopped(); result != "" {
		return result
	}
	if !approved {
		return DeviceRejected
	}
	if !runner.Claim(ctx, action) {
		if result := stopped(); result != "" {
			return result
		}
		return DeviceClaimLost
	}
	if result := stopped(); result != "" {
		return result
	}
	if runner.Execute(ctx, args) != nil {
		return DeviceFailed
	}
	return DeviceCompleted
}
