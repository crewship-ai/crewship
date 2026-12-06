package provider

import "context"

// GatewayAuditSink stores the sidecar MCP gateway audit records still pending
// in a crew runtime's spool (internal/mcpauditspool format). A provider calls
// it with the raw spool, read out of the running container, before it stops or
// removes that container: the spool lives on the container's tmpfs and does
// not survive the stop.
//
// crewID is the crew the provider verified the container belongs to; the
// sink binds every record to it exactly as the audit endpoint binds records to
// a crew-bound sidecar token. Storage must be idempotent by event id and
// phase, because the sidecar may still deliver the same records itself. A nil
// error means every pending record is stored or was refused for good; an
// error means some could not be stored now.
type GatewayAuditSink func(ctx context.Context, crewID string, spool []byte) error

// GatewayAuditDrainer is a provider that drains the audit spool of a running
// crew runtime before it stops or removes it.
type GatewayAuditDrainer interface {
	// SetGatewayAuditSink takes the sink and the sidecar's default state
	// directory (sidecar.DefaultRunStateDir).
	SetGatewayAuditSink(sink GatewayAuditSink, stateDir string)
}
