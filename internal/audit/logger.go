/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package audit provides structured audit logging for filesystem quota actions.
// It records creation, modification, deletion, and cleanup of quotas,
// and supports querying and filtering these logs from the CLI or API.
package audit

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Logger handles audit logging
type Logger struct {
	mu          sync.Mutex
	writer      io.Writer
	file        *os.File
	filePath    string
	nodeName    string
	agentID     string
	maxFileSize int64
	enabled     bool
}

// Config holds audit logger configuration
type Config struct {
	Enabled     bool
	FilePath    string
	MaxFileSize int64 // Max file size in bytes before rotation
	NodeName    string
	AgentID     string
}

// DefaultConfig returns default audit configuration
func DefaultConfig() Config {
	hostname, _ := os.Hostname()
	return Config{
		Enabled:     true,
		FilePath:    "/var/log/nfs-quota-agent/audit.log",
		MaxFileSize: 100 * 1024 * 1024, // 100MB
		NodeName:    hostname,
		AgentID:     fmt.Sprintf("agent-%d", os.Getpid()),
	}
}

// NewLogger creates a new audit logger
func NewLogger(config Config) (*Logger, error) {
	logger := &Logger{
		filePath:    config.FilePath,
		nodeName:    config.NodeName,
		agentID:     config.AgentID,
		maxFileSize: config.MaxFileSize,
		enabled:     config.Enabled,
	}

	if !config.Enabled {
		logger.writer = io.Discard
		return logger, nil
	}

	// Create directory if not exists. The audit log holds per-PV mutation
	// history and is read by root via a hostPath mount; group-readable is
	// enough, so it is not world-readable/-writable.
	dir := filepath.Dir(config.FilePath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return nil, fmt.Errorf("failed to create audit log directory: %w", err)
	}

	// Open or create audit log file. See the directory comment above for why
	// this is group-readable (0640) rather than world-readable.
	file, err := os.OpenFile(config.FilePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0640)
	if err != nil {
		return nil, fmt.Errorf("failed to open audit log file: %w", err)
	}

	logger.file = file
	logger.writer = file

	return logger, nil
}

// NewWriterLogger returns a logger writing to w, without a file or rotation.
func NewWriterLogger(w io.Writer) *Logger {
	return &Logger{writer: w, enabled: true}
}

// Log writes an audit entry
func (l *Logger) Log(entry Entry) error {
	if !l.enabled {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// Set common fields
	entry.Timestamp = time.Now().UTC()
	entry.NodeName = l.nodeName
	entry.AgentID = l.agentID

	// Encode to JSON
	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("failed to marshal audit entry: %w", err)
	}

	// Check if rotation is needed
	if l.file != nil {
		if err := l.rotateIfNeeded(); err != nil {
			// Log rotation error but continue
			fmt.Fprintf(os.Stderr, "Warning: audit log rotation failed: %v\n", err)
		}
	}

	// Write entry
	if _, err := l.writer.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("failed to write audit entry: %w", err)
	}

	return nil
}

// AttemptContext carries the per-reconcile-attempt fields that cut across
// every audit action a single ensureQuota/ensureQuotaMutated call can
// produce (#14): the correlation ID joining this attempt's audit entries
// and slog lines, what the backend actually enforced (when known), and
// which QuotaPolicy (if any) shaped the requested size. The caller (agent.go)
// decides what belongs in each field for a given call -- e.g. EnforcedQuota
// is only ever set for a successful apply -- so this struct is a plain
// carrier, not a policy of its own. The zero value leaves every Entry field
// it maps to empty/omitted, identical to this method's behavior before
// AttemptContext existed; every call site outside the ensureQuota path
// (LogQuotaDelete, LogCleanup) doesn't take one at all for that reason.
type AttemptContext struct {
	CorrelationID string
	EnforcedQuota int64
	Policy        *PolicyProvenance
}

// LogQuotaCreate logs quota creation
func (l *Logger) LogQuotaCreate(pvName, namespace, pvcName, path, projectName string, projectID uint32, quotaBytes int64, fsType string, err error, attempt AttemptContext) {
	entry := Entry{
		Action:        ActionCreate,
		CorrelationID: attempt.CorrelationID,
		PVName:        pvName,
		Namespace:     namespace,
		PVCName:       pvcName,
		Path:          path,
		ProjectID:     projectID,
		ProjectName:   projectName,
		NewQuota:      quotaBytes,
		EnforcedQuota: attempt.EnforcedQuota,
		FSType:        fsType,
		Success:       err == nil,
		Policy:        attempt.Policy,
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// LogProjectIDAllocationFailure logs a failure to allocate a project ID for
// path (e.g. exhaustion of the configured ID range) -- distinct from
// LogQuotaCreate/LogQuotaUpdate, which both require a projectID that, by
// definition, doesn't exist yet when allocation itself is what failed. Only
// ever called with a non-nil err; Success is always false.
func (l *Logger) LogProjectIDAllocationFailure(pvName, namespace, pvcName, path, projectName string, err error, attempt AttemptContext) {
	entry := Entry{
		Action:        ActionAllocate,
		CorrelationID: attempt.CorrelationID,
		PVName:        pvName,
		Namespace:     namespace,
		PVCName:       pvcName,
		Path:          path,
		ProjectName:   projectName,
		Success:       false,
		Error:         err.Error(),
		Policy:        attempt.Policy,
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// LogQuotaVerificationFailure logs a read-back verification failure: the
// quota apply command itself succeeded, but the on-disk state afterward
// didn't match quotaBytes (#10). Distinct from LogQuotaCreate/LogQuotaUpdate
// with a non-nil err, which cover the apply command itself failing -- this
// is "the tool reported success but lied." Only ever called with a non-nil
// err; Success is always false.
func (l *Logger) LogQuotaVerificationFailure(pvName, path, projectName string, projectID uint32, quotaBytes int64, fsType string, err error, attempt AttemptContext) {
	entry := Entry{
		Action:        ActionVerifyFailed,
		CorrelationID: attempt.CorrelationID,
		PVName:        pvName,
		Path:          path,
		ProjectID:     projectID,
		ProjectName:   projectName,
		NewQuota:      quotaBytes,
		EnforcedQuota: attempt.EnforcedQuota,
		FSType:        fsType,
		Success:       false,
		Error:         err.Error(),
		Policy:        attempt.Policy,
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// LogQuotaUpdate logs quota update
func (l *Logger) LogQuotaUpdate(pvName, path, projectName string, projectID uint32, oldQuota, newQuota int64, fsType string, err error, attempt AttemptContext) {
	entry := Entry{
		Action:        ActionUpdate,
		CorrelationID: attempt.CorrelationID,
		PVName:        pvName,
		Path:          path,
		ProjectID:     projectID,
		ProjectName:   projectName,
		OldQuota:      oldQuota,
		NewQuota:      newQuota,
		EnforcedQuota: attempt.EnforcedQuota,
		FSType:        fsType,
		Success:       err == nil,
		Policy:        attempt.Policy,
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// LogQuotaRestore logs an apply that writes a lost mapping line back with the
// limit in force: an UPDATE from that limit to itself.
func (l *Logger) LogQuotaRestore(pvName, path, projectName string, projectID uint32, quotaBytes int64, fsType string, err error, attempt AttemptContext) {
	entry := Entry{
		Action:        ActionUpdate,
		Reason:        ReasonMappingRestored,
		CorrelationID: attempt.CorrelationID,
		PVName:        pvName,
		Path:          path,
		ProjectID:     projectID,
		ProjectName:   projectName,
		OldQuota:      quotaBytes,
		NewQuota:      quotaBytes,
		EnforcedQuota: attempt.EnforcedQuota,
		FSType:        fsType,
		Success:       err == nil,
		Policy:        attempt.Policy,
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// LogBindingRejected logs a StorageClass-restricted policy rejection
// caused by an ambiguous path fallback (Fallback=true) (#14).
// Success is always false, and path records the original NFS export path,
// never the untrusted fallback local path.
func (l *Logger) LogBindingRejected(pvName, namespace, pvcName, nfsPath string, err error, attempt AttemptContext) {
	entry := Entry{
		Action:        ActionBindingRejected,
		CorrelationID: attempt.CorrelationID,
		PVName:        pvName,
		Namespace:     namespace,
		PVCName:       pvcName,
		Path:          nfsPath,
		Success:       false,
		Policy:        attempt.Policy,
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// LogDecisionUpdated logs a decision refresh when filesystem quota bytes
// are unchanged (cache hit) but policy decision metadata changed (#14).
func (l *Logger) LogDecisionUpdated(pvName, namespace, pvcName, path string, newQuota int64, fsType string, attempt AttemptContext) {
	entry := Entry{
		Action:        ActionDecisionUpdated,
		CorrelationID: attempt.CorrelationID,
		PVName:        pvName,
		Namespace:     namespace,
		PVCName:       pvcName,
		Path:          path,
		NewQuota:      newQuota,
		EnforcedQuota: attempt.EnforcedQuota,
		FSType:        fsType,
		Success:       true,
		Policy:        attempt.Policy,
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// Removal says why a quota or its mapping was removed.
type Removal struct {
	Reason       string
	ReplacedByPV string
	OldQuota     int64
	FSType       string
}

// LogQuotaDelete logs quota deletion
func (l *Logger) LogQuotaDelete(pvName, path, projectName string, projectID uint32, err error, removal ...Removal) {
	entry := Entry{
		Action:      ActionDelete,
		PVName:      pvName,
		Path:        path,
		ProjectID:   projectID,
		ProjectName: projectName,
		Success:     err == nil,
	}
	for _, r := range removal {
		entry.Reason, entry.ReplacedByPV = r.Reason, r.ReplacedByPV
		entry.OldQuota, entry.FSType = r.OldQuota, r.FSType
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// LogCleanup logs cleanup operation
func (l *Logger) LogCleanup(path, projectName string, projectID uint32, err error) {
	entry := Entry{
		Action:      ActionCleanup,
		Path:        path,
		ProjectID:   projectID,
		ProjectName: projectName,
		Success:     err == nil,
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if err := l.Log(entry); err != nil {
		slog.Warn("Failed to write audit log entry", "action", entry.Action, "error", err)
	}
}

// rotateIfNeeded rotates the log file if it exceeds max size
func (l *Logger) rotateIfNeeded() error {
	if l.file == nil || l.maxFileSize <= 0 {
		return nil
	}

	info, err := l.file.Stat()
	if err != nil {
		return err
	}

	if info.Size() < l.maxFileSize {
		return nil
	}

	// Close current file
	if err := l.file.Close(); err != nil {
		return fmt.Errorf("failed to close audit log file for rotation: %w", err)
	}

	// Rotate file
	timestamp := time.Now().Format("20060102-150405")
	rotatedPath := fmt.Sprintf("%s.%s", l.filePath, timestamp)
	if err := os.Rename(l.filePath, rotatedPath); err != nil {
		return err
	}

	// Open new file. Group-readable (0640), matching the initial open above.
	file, err := os.OpenFile(l.filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0640)
	if err != nil {
		return err
	}

	l.file = file
	l.writer = file

	return nil
}

// Close closes the audit logger
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.file != nil {
		return l.file.Close()
	}
	return nil
}
