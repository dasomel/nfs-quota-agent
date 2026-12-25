package doctor

import (
	"fmt"
	"io"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// WriteTable prints one line per check, with what to do below it.
func WriteTable(w io.Writer, r Report) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%-7s %-16s %s\n", "STATUS", "CHECK", "FINDING")
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "%-7s %-16s %s\n", c.Status, c.ID, status.Sanitize(c.Finding))
		if c.Status == OK {
			continue
		}
		if c.Fix != nil {
			fmt.Fprintf(&b, "        fix: %s\n", status.Sanitize(*c.Fix))
		}
		if c.Doc != nil {
			fmt.Fprintf(&b, "        see: %s\n", *c.Doc)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// WriteJSON prints the report as one JSON document.
func WriteJSON(w io.Writer, r Report) error { return status.WriteJSON(w, r) }
