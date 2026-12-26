// kanbanbridgewiring.go — composition root for the Crier→Hermes kanban card
// bridge (specs/CRIER-HERMES-REMOTE-HTTP-V2.md). Disabled unless every input
// is present and valid: an invalid value refuses the boot rather than arming
// a weaker bridge (the same posture as the boardctl bridge and the A2A gate).
// The destination is pinned to the crier-kanban-http/2 protocol (§6): a
// destination that does not answer the authenticated capability endpoint with
// the binding capability set — including any stock destination — refuses the
// boot instead of degrading (parent ruling 2026-12-25). Values are
// install-agnostic: no host, path or address is baked in.
//
// Inputs (all required unless defaulted):
//
//	CR_KANBAN_BRIDGE_ENABLED                  "true" arms the bridge
//	CR_KANBAN_BRIDGE_POLICY_FILE XOR CR_KANBAN_BRIDGE_POLICY   (admin grants)
//	CR_KANBAN_BRIDGE_DESTINATION_URL          bare destination origin
//	  (https required; plain http only to a loopback test instance)
//	CR_KANBAN_BRIDGE_DESTINATION_TOKEN        machine credential (env) XOR
//	CR_KANBAN_BRIDGE_DESTINATION_TOKEN_FILE   credential file (read per use)
//	CR_KANBAN_BRIDGE_EXPECT_INSTANCE_ID       optional destination instance pin
//	CR_KANBAN_BRIDGE_LEDGER_PATH              absolute durable JSONL ledger
//	CR_KANBAN_BRIDGE_AUDIT_FILE               absolute JSONL audit sink
//	CR_KANBAN_BRIDGE_TIMEOUT_SECS             invocation deadline, default 30 (5..120)
//	CR_KANBAN_BRIDGE_MAX_CONCURRENCY          global invocation bound, default 2 (1..8)
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/crier-dev/crier/config"
	"github.com/crier-dev/crier/internal/kanbanbridge"
	"github.com/crier-dev/crier/internal/registry"
)

func composeKanbanBridge(getenv config.Getenv, registryHandler *registry.Handler, regStore registry.Store) (*kanbanbridge.Bridge, error) {
	policyFile := getenv("CR_KANBAN_BRIDGE_POLICY_FILE")
	policyInline := getenv("CR_KANBAN_BRIDGE_POLICY")
	if (policyFile == "") == (policyInline == "") {
		return nil, errors.New("exactly one of CR_KANBAN_BRIDGE_POLICY_FILE or CR_KANBAN_BRIDGE_POLICY is required")
	}
	var policy *kanbanbridge.Policy
	var err error
	if policyFile != "" {
		policy, err = kanbanbridge.LoadPolicy(policyFile)
	} else {
		policy, err = kanbanbridge.ParsePolicy([]byte(policyInline))
	}
	if err != nil {
		return nil, fmt.Errorf("kanban bridge policy: %w", err)
	}
	baseURL := getenv("CR_KANBAN_BRIDGE_DESTINATION_URL")
	if baseURL == "" {
		return nil, errors.New("CR_KANBAN_BRIDGE_DESTINATION_URL is required (bare origin of the crier-kanban-http/2 destination)")
	}
	tokenFile := getenv("CR_KANBAN_BRIDGE_DESTINATION_TOKEN_FILE")
	tokenEnv := getenv("CR_KANBAN_BRIDGE_DESTINATION_TOKEN")
	if (tokenFile == "") == (tokenEnv == "") {
		return nil, errors.New("exactly one of CR_KANBAN_BRIDGE_DESTINATION_TOKEN or CR_KANBAN_BRIDGE_DESTINATION_TOKEN_FILE is required")
	}
	token := func() (string, error) {
		if tokenEnv != "" {
			return tokenEnv, nil
		}
		// Read per use: rotation takes effect without a restart, and the
		// credential never sits in process memory longer than one call.
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", err
		}
		return string(bytes.TrimSpace(raw)), nil
	}
	timeout := 30 * time.Second
	if raw := getenv("CR_KANBAN_BRIDGE_TIMEOUT_SECS"); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 5 || n > 120 {
			return nil, errors.New("CR_KANBAN_BRIDGE_TIMEOUT_SECS must be an integer 5..120")
		}
		timeout = time.Duration(n) * time.Second
	}
	maxConc := 2
	if raw := getenv("CR_KANBAN_BRIDGE_MAX_CONCURRENCY"); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 1 || n > 8 {
			return nil, errors.New("CR_KANBAN_BRIDGE_MAX_CONCURRENCY must be an integer 1..8")
		}
		maxConc = n
	}
	client, err := kanbanbridge.NewClient(kanbanbridge.ClientConfig{
		BaseURL:            baseURL,
		Token:              token,
		Timeout:            timeout,
		ExpectedInstanceID: getenv("CR_KANBAN_BRIDGE_EXPECT_INSTANCE_ID"),
	})
	if err != nil {
		return nil, fmt.Errorf("kanban bridge destination: %w", err)
	}
	ledger, err := kanbanbridge.OpenLedger(getenv("CR_KANBAN_BRIDGE_LEDGER_PATH"))
	if err != nil {
		return nil, fmt.Errorf("kanban bridge ledger: %w", err)
	}
	auditor, err := kanbanbridge.OpenAuditor(getenv("CR_KANBAN_BRIDGE_AUDIT_FILE"))
	if err != nil {
		_ = ledger.Close()
		return nil, fmt.Errorf("kanban bridge audit: %w", err)
	}
	bridge, err := kanbanbridge.NewBridge(kanbanbridge.BridgeConfig{
		Policy: policy, Ledger: ledger, Client: client, Audit: auditor,
		MaxConcurrency: maxConc, Timeout: timeout,
	}, registryHandler, regStore)
	if err != nil {
		_ = ledger.Close()
		return nil, err
	}
	return bridge, nil
}
