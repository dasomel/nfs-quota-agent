package audit

import (
	"encoding/json"
	"io"
)

// WriteJSON writes each entry as one line of JSON, encoded as Logger.Log
// encodes it, so `audit --format=json` prints the lines of the log file.
func WriteJSON(w io.Writer, entries []Entry) error {
	enc := json.NewEncoder(w)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	return nil
}
