package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/spf13/cobra"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/output"
	computeapi "github.com/ftarasenko/koc/pkg/openstack/compute"
)

// "compute host evacuate" — rebuild every server of a *failed* compute host on
// other hosts. python-novaclient's `nova host-evacuate`
// (novaclient/v2/shell.py do_host_evacuate).
//
// This is the disaster-recovery drain, not the maintenance one, and nova
// enforces the difference: compute_api.evacuate reads the source host's service
// record and raises ComputeServiceInUse unless it is down. So the precondition
// is the exact opposite of the other two verbs' — which is why koc checks it
// once, up front, rather than collecting the same 409 once per server.

// hostEvacuateFlags holds the options accepted by "compute host evacuate".
type hostEvacuateFlags struct {
	hostDrainFlags
	targetHost        string
	preserveEphemeral bool
	restorePowerState bool
	force             bool
}

func newComputeHostEvacuateCommand(a *auth.Options, o *output.Options) *cobra.Command {
	f := &hostEvacuateFlags{}
	cmd := &cobra.Command{
		Use:   "evacuate <host>",
		Short: "Rebuild selected servers from a failed compute host on other hosts",
		Long: strings.TrimSpace(`
Evacuate servers from <host> after it has failed. Fence the source host first.
Nova requires its nova-compute service to be DOWN. For maintenance on a live
host use "compute host drain" or "compute host drain --cold".

By default, select every server on the host across all projects. Narrow the
selection with --name, --status and --project. Preview it with --dry-run.
Nova can evacuate ACTIVE, SHUTOFF and ERROR servers. The destination rebuilds
each server from its image or boot volume. Data on inaccessible local
ephemeral disks is lost.

Compute API 2.95 and later leaves evacuated servers stopped. Earlier versions
preserve their power state. --wait alone only verifies the move.
--restore-power-state implies --wait and starts a server only if it was
ACTIVE and settled SHUTOFF on a different host. It then verifies ACTIVE.
The per-server --wait-timeout covers both phases. Any failure exits non-zero.

--force skips the scheduler's verification of --target-host. Nova removed it at
microversion 2.68, so it only reaches clouds negotiating 2.29 to 2.67.`),
		Args: hostArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.Validate(); err != nil {
				return err
			}
			if err := f.validate(); err != nil {
				return err
			}
			if f.force && f.targetHost == "" {
				return fmt.Errorf("--force has no effect without --target-host")
			}
			ctx := cmd.Context()
			client, err := f.newHostClient(ctx, a)
			if err != nil {
				return err
			}
			progress := cmd.ErrOrStderr()
			mode, err := evacuateDrainMode(client, f, progress)
			if err != nil {
				return err
			}
			return runHostDrain(ctx, client, o, args[0], &f.hostDrainFlags, mode, drainOutput{table: cmd.OutOrStdout(), progress: progress})
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.targetHost, "target-host", "",
		"evacuate selected servers to this host (omit to let the scheduler choose per server)")
	fl.BoolVar(&f.preserveEphemeral, "preserve-ephemeral", false,
		"KeyStack: preserve the ephemeral partition during evacuation")
	fl.BoolVar(&f.restorePowerState, "restore-power-state", false,
		"start previously ACTIVE servers if they arrive SHUTOFF and verify ACTIVE (implies --wait)")
	fl.BoolVar(&f.force, "force", false,
		"skip the scheduler's verification of --target-host (compute API 2.29 to 2.67)")
	registerHostDrainFlags(cmd, &f.hostDrainFlags, "evacuated")
	return cmd
}

func evacuateDrainMode(client *gophercloud.ServiceClient, f *hostEvacuateFlags, progress writerTo) (*drainMode, error) {
	action, err := evacuateBody(client, f, progress)
	if err != nil {
		return nil, err
	}
	mode := &drainMode{
		name:      "evacuation",
		pastTense: "evacuated",
		eligible:  evacuable,
		whyNot: func(status string) string {
			return whyNotEligible("evacuated", status)
		},
		precheck: requireComputeServiceDown,
		action:   map[string]any{"evacuate": action},
	}
	if f.restorePowerState {
		f.wait = true
		// A move can succeed even when a subsequent start fails.
		mode.pastTense = "completed"
		mode.planDetail = func(status string) string {
			if statusIn(status, "ACTIVE") {
				return "start if SHUTOFF"
			}
			return ""
		}
		mode.finish = restoreEvacuatedPower
	}
	return mode, nil
}

// Nova 2.95+ leaves evacuated servers stopped. Older clouds may already
// have restored power. Only act on the UUID and initial state in the plan.
func restoreEvacuatedPower(ctx context.Context, client *gophercloud.ServiceClient, server *drainResult, status string) (string, error) {
	if !statusIn(server.status, "ACTIVE") || statusIn(status, "ACTIVE") {
		return "status " + status, nil
	}
	if !statusIn(status, "SHUTOFF") {
		return "", fmt.Errorf("evacuated but cannot restore power from status %s", status)
	}
	if err := computeapi.StartServer(ctx, client, server.id); err != nil {
		return "", fmt.Errorf("evacuated but start failed: %s", drainError(err))
	}
	if err := computeapi.WaitForServerStatus(ctx, client, server.id, []string{"ACTIVE"}, statusPollInterval); err != nil {
		return "", fmt.Errorf("evacuated but could not verify ACTIVE after start: %s", drainError(err))
	}
	return "started (status ACTIVE)", nil
}

// writerTo names the writer the body builder warns through. It exists so the
// signature reads as "somewhere to warn", matching liveMigrateBody's.
type writerTo = interface{ Write(p []byte) (int, error) }

// evacuateBody builds the evacuate action, shared by every server in the run.
//
// It is computeapi.EvacuateBody, as runServerEvacuate sends for the
// single-server verb. adminPass is deliberately absent: one password across a
// host's worth of servers is not a thing worth offering, and novaclient's
// host-evacuate does not offer it either.
func evacuateBody(client *gophercloud.ServiceClient, f *hostEvacuateFlags, progress writerTo) (map[string]any, error) {
	// force was added at 2.29 and removed at 2.68. Sending it above that makes
	// nova reject the whole request, so computeapi.EvacuateBody drops it there
	// and the drain says so rather than failing over a flag that no longer
	// exists.
	if f.force && computeSupportsMicroversion(client, computeapi.EvacuateForceRemovedMicroversion) {
		if _, err := fmt.Fprintln(progress,
			"warning: --force was removed from the evacuate action at compute API 2.68; ignoring"); err != nil {
			return nil, err
		}
	}
	return computeapi.EvacuateBody(client, computeapi.EvacuateOpts{
		Host:              f.targetHost,
		PreserveEphemeral: f.preserveEphemeral,
		Force:             f.force,
	}), nil
}

// evacuable reports whether nova will accept an evacuation for a server in this
// status. nova/compute/api.py decorates evacuate with
// @check_instance_state(vm_state=[vm_states.ACTIVE, vm_states.STOPPED,
// vm_states.ERROR], task_state=None) — ERROR included, because evacuation is
// what you reach for once instances have failed with their host.
func evacuable(status string) bool {
	return statusIn(status, "ACTIVE", "SHUTOFF", "ERROR")
}

// requireComputeServiceDown refuses to start an evacuation while nova still
// considers the host alive.
//
// compute_api.evacuate raises ComputeServiceInUse when the source service is
// up, so without this every server on the host would come back as its own
// identical 409 and the operator would have to read a table to learn one fact
// about the host. A service koc cannot read is not an obstacle — nova will
// still enforce it — so an unanswerable check lets the drain proceed.
func requireComputeServiceDown(ctx context.Context, client *gophercloud.ServiceClient, host string) error {
	svc, found, ok := computeServiceOn(ctx, client, host)
	if !ok {
		return nil
	}
	if !found {
		return unknownHostError(host)
	}
	if strings.EqualFold(svc.State, "up") {
		return fmt.Errorf("compute service on host %q is still up; nova refuses to evacuate a live host.\n"+
			"Use `koc compute host drain %s` to empty it without downtime, "+
			"`koc compute host drain %s --cold` to empty it with a reboot, or wait for the service "+
			"to be reported down", host, host, host)
	}
	return nil
}
