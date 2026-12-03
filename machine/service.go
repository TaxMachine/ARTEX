// Package machine implements ARTEX's native machine access: allowlisted VM
// lifecycle (libvirt or operator scripts), SSH exec/transfer, machine-credential
// resolution and evidence recording.
//
// Every operation starts from a row in the machines table. Agent input only ever
// names a machine; hosts, domains, scripts and ports come from the database.
package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TaxMachine/ARTEX/db"
	"github.com/TaxMachine/ARTEX/intercept"
)

// ConvIDFromContext is re-exported so the machine layer can read a retest
// conversation from the call context without importing intercept at call sites.
var ConvIDFromContext = intercept.ConvIDFromContext

// protectedDomains are never mutated by ARTEX, even if someone registers them.
// Deliberately empty since the operator's `protected` column (machines.protected)
// is the single source of truth: a name-based list silently contradicted it
// (office-vm was protected=false yet refused lifecycle, deadlocking a task's
// recovery sentinels behind "on the protected list").
var protectedDomains = map[string]bool{}

// Service is the machine backend shared by the agent tools and the HTTP API.
type Service struct {
	pg      *db.DB
	dataDir string
}

// New builds a Service. dataDir receives downloaded pcaps (data/machine_captures).
func New(pg *db.DB, dataDir string) *Service {
	return &Service{pg: pg, dataDir: strings.TrimRight(dataDir, "/")}
}

// defaultSvc is the process-wide backend set once at server startup. ToolSets
// created afterwards pick it up automatically; an explicit SetMachines still wins.
var defaultSvc *Service

// SetDefault installs the process-wide machine backend.
func SetDefault(s *Service) { defaultSvc = s }

// Default returns the process-wide backend (nil before startup/tests).
func Default() *Service { return defaultSvc }

// DB exposes the store for the server's listing/UI handlers.
func (s *Service) DB() *db.DB { return s.pg }

// List returns the registered machines.
func (s *Service) List() ([]db.Machine, error) { return s.pg.Machines().List() }

// Machine resolves one registered machine by name.
func (s *Service) Machine(name string) (db.Machine, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return db.Machine{}, errors.New("machine is required")
	}
	m, err := s.pg.Machines().Get(name)
	if err != nil {
		return db.Machine{}, fmt.Errorf("unknown machine %q (register it in Machines first)", name)
	}
	return m, nil
}

func (s *Service) guardMutation(m db.Machine) error {
	if m.Protected {
		return fmt.Errorf("machine %s is marked protected; lifecycle changes are refused", m.Name)
	}
	if protectedDomains[strings.ToLower(m.Name)] || protectedDomains[strings.ToLower(m.Domain)] {
		return fmt.Errorf("machine %s is on the protected list; lifecycle changes are refused", m.Name)
	}
	return nil
}

// TaskScopeOf resolves the task a machine operation belongs to. A task-bound
// call uses taskID directly; a task-less caller (retest conversation, chat)
// that carries a conversation id inherits the retest's origin task, so SSH
// credentials and machine evidence attribute to the finding's task.
func (s *Service) TaskScopeOf(ctx context.Context, taskID int64) int64 {
	if taskID > 0 {
		return taskID
	}
	conv := ConvIDFromContext(ctx)
	if conv == 0 {
		return 0
	}
	id, err := s.pg.RetestOriginTask(context.Background(), conv)
	if err != nil {
		return 0
	}
	return id
}

// Credential resolves the SSH credential for a machine and task. An explicit id
// wins; otherwise the newest task credential with protocol=ssh whose domain is
// the machine host or name (and username, when supplied).
func host0(m db.Machine) string { return strings.ToLower(strings.TrimSpace(m.Host)) }

func (s *Service) Credential(taskID int64, m db.Machine, username string, credentialID int64) (db.TaskCredential, error) {
	if taskID <= 0 {
		// Operator scope (no task, no conversation): machine-level credentials
		// only — the Machines page's test-connection / lab-state / console.
		if c, ok := machineLevelCredential(m, username); ok {
			return c, nil
		}
		return db.TaskCredential{}, errors.New("machine tools need a running task or a machine-level credential (config.ssh_credentials)")
	}
	if credentialID > 0 {
		c, err := s.pg.Credential(taskID, credentialID)
		if err != nil {
			return c, fmt.Errorf("credential %d not found in this task", credentialID)
		}
		if c.Protocol != "ssh" {
			return c, fmt.Errorf("credential %d is protocol %s, not ssh", c.ID, c.Protocol)
		}
		return c, nil
	}
	list, err := s.pg.TaskCredentials(taskID)
	if err != nil {
		return db.TaskCredential{}, err
	}
	// The operator can pin the default account per machine (lab VMs use the
	// unprivileged lpeuser for LPE work; admin actions pass username explicitly).
	if strings.TrimSpace(username) == "" {
		if v, ok := m.Config["default_username"].(string); ok {
			username = v
		}
	}
	host := strings.ToLower(strings.TrimSpace(m.Host))
	name := strings.ToLower(strings.TrimSpace(m.Name))
	// Machine-level credentials: injected into every task touching that
	// machine when no task credential matches, so SSH works out of the box
	// without re-attaching credentials per task.
	// Shape: [{"username":"taxmachine","secret_type":"key","private_key":"..."}]
	if len(list) == 0 {
		if c, ok := machineLevelCredential(m, username); ok {
			return c, nil
		}
	}
	var best *db.TaskCredential
	for i := range list {
		c := &list[i]
		if c.Protocol != "ssh" {
			continue
		}
		d := strings.ToLower(strings.TrimSpace(c.Domain))
		if d != host && d != name {
			continue
		}
		if u := strings.TrimSpace(username); u != "" && !strings.EqualFold(c.Username, u) {
			continue
		}
		if best == nil || c.ID > best.ID {
			best = c
		}
	}
	if best == nil {
		if c, ok := machineLevelCredential(m, username); ok {
			return c, nil
		}
		return db.TaskCredential{}, fmt.Errorf(
			"no ssh credential for machine %s (host %s). Ask the operator, or save one with "+
				"save_task_credential(protocol=\"ssh\", domain=\"%s\", username=\"...\", ...)", m.Name, m.Host, m.Host)
	}
	return *best, nil
}

// machineLevelCredential reads config.ssh_credentials (set from the Machines
// page): one key/password that works for every scope — tasks AND operators.
// Explicit username filter applies; first match wins.
func machineLevelCredential(m db.Machine, username string) (db.TaskCredential, bool) {
	raw, ok := m.Config["ssh_credentials"].([]any)
	if !ok {
		return db.TaskCredential{}, false
	}
	type mc struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		SecretType string `json:"secret_type"`
		PrivateKey string `json:"private_key"`
	}
	for _, e := range raw {
		b, err := json.Marshal(e)
		if err != nil {
			continue
		}
		var c mc
		if json.Unmarshal(b, &c) != nil || c.Username == "" {
			continue
		}
		if c.SecretType != "key" && c.SecretType != "password" && c.Password == "" && c.PrivateKey == "" {
			continue
		}
		if u := strings.TrimSpace(username); u != "" && !strings.EqualFold(c.Username, u) {
			continue
		}
		if c.SecretType == "" {
			if c.PrivateKey != "" {
				c.SecretType = "key"
			} else {
				c.SecretType = "password"
			}
		}
		return db.TaskCredential{
			Protocol: "ssh", Domain: host0(m), Port: m.SSHPort,
			Username: c.Username, Password: c.Password,
			SecretType: c.SecretType, PrivateKey: c.PrivateKey,
			Source: "machine", Note: "machine-level credential",
		}, true
	}
	return db.TaskCredential{}, false
}

// sshTarget resolves host/port/user/secret for an SSH call.
func (s *Service) sshTarget(taskID int64, machineName, username string, credentialID int64) (db.Machine, db.TaskCredential, error) {
	m, err := s.Machine(machineName)
	if err != nil {
		return m, db.TaskCredential{}, err
	}
	if strings.TrimSpace(m.Host) == "" {
		return m, db.TaskCredential{}, fmt.Errorf("machine %s has no host address", m.Name)
	}
	c, err := s.Credential(taskID, m, username, credentialID)
	if err != nil {
		return m, db.TaskCredential{}, err
	}
	return m, c, nil
}

// link records the task->machine dependency used by the startup boot sequence.
func (s *Service) link(taskID int64, m db.Machine) {
	if taskID > 0 {
		_ = s.pg.Machines().LinkTaskMachine(taskID, m.ID)
	}
}

// record writes one machine event, capping stored text so a huge transfer cannot
// bloat the database. The tool result is capped separately.
func (s *Service) record(e db.MachineEvent) (int64, error) {
	e.Stdout = truncate(e.Stdout, storedOutputCap)
	e.Stderr = truncate(e.Stderr, storedOutputCap)
	e.Command = truncate(e.Command, 16*1024)
	return s.pg.Machines().RecordEvent(e)
}

const (
	storedOutputCap = 128 * 1024
	returnOutputCap = 32 * 1024
)

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("\n...[truncated %d bytes]", len(s)-n)
}

func nowPtr(t time.Time) *time.Time { return &t }
