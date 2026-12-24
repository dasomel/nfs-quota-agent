package audit

import (
	"encoding/json"
	"io"
	"time"
)

// Document is what `audit --format=json` writes: the entries oldest first and
// how many there are, as GET /api/audit wraps them.
type Document struct {
	Total   int         `json:"total"`
	Entries []JSONEntry `json:"entries"`
}

// JSONEntry is Entry under the CLI's lowerCamelCase names. Every field is
// always present; null means the entry does not record it.
//
// D4: Entry keeps its snake_case tags because they are the format of the log
// file on disk and of /api/audit. Cost: two spellings of one record, held
// together by TestJSONEntryMirrorsEntry. Escape hatch: read the log file, which
// is JSON Lines of Entry.
type JSONEntry struct {
	Timestamp     time.Time   `json:"timestamp"`
	Action        Action      `json:"action"`
	CorrelationID *string     `json:"correlationId"`
	PVName        *string     `json:"pvName"`
	Namespace     *string     `json:"namespace"`
	PVCName       *string     `json:"pvcName"`
	Path          string      `json:"path"`
	Reason        *string     `json:"reason"`
	ReplacedByPV  *string     `json:"replacedByPv"`
	ProjectID     *uint32     `json:"projectId"`
	ProjectName   *string     `json:"projectName"`
	OldQuota      *int64      `json:"oldQuotaBytes"`
	NewQuota      *int64      `json:"newQuotaBytes"`
	EnforcedQuota *int64      `json:"enforcedQuotaBytes"`
	FSType        *string     `json:"fsType"`
	Success       bool        `json:"success"`
	Error         *string     `json:"error"`
	NodeName      *string     `json:"nodeName"`
	AgentID       *string     `json:"agentId"`
	Policy        *JSONPolicy `json:"policy"`
}

// JSONPolicy is PolicyProvenance under the CLI's names.
type JSONPolicy struct {
	Name       string  `json:"name"`
	UID        string  `json:"uid"`
	Generation int64   `json:"generation"`
	Outcome    string  `json:"outcome"`
	DecisionID *string `json:"decisionId"`
}

// optional is nil for the zero value, which Entry's omitempty leaves out.
func optional[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func toJSONEntry(e Entry) JSONEntry {
	out := JSONEntry{
		Timestamp:     e.Timestamp,
		Action:        e.Action,
		CorrelationID: optional(e.CorrelationID),
		PVName:        optional(e.PVName),
		Namespace:     optional(e.Namespace),
		PVCName:       optional(e.PVCName),
		Path:          e.Path,
		Reason:        optional(e.Reason),
		ReplacedByPV:  optional(e.ReplacedByPV),
		ProjectID:     optional(e.ProjectID),
		ProjectName:   optional(e.ProjectName),
		OldQuota:      optional(e.OldQuota),
		NewQuota:      optional(e.NewQuota),
		EnforcedQuota: optional(e.EnforcedQuota),
		FSType:        optional(e.FSType),
		Success:       e.Success,
		Error:         optional(e.Error),
		NodeName:      optional(e.NodeName),
		AgentID:       optional(e.AgentID),
	}
	if p := e.Policy; p != nil {
		out.Policy = &JSONPolicy{Name: p.Name, UID: p.UID, Generation: p.Generation,
			Outcome: p.Outcome, DecisionID: optional(p.DecisionID)}
	}
	return out
}

// WriteJSON writes entries as one Document.
func WriteJSON(w io.Writer, entries []Entry) error {
	doc := Document{Total: len(entries), Entries: []JSONEntry{}}
	for _, e := range entries {
		doc.Entries = append(doc.Entries, toJSONEntry(e))
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}
