package dpo

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
)

// Record is the on-disk JSONL shape of one preference pair. The prompt / chosen
// / rejected fields match the schema a trl DPOTrainer consumes directly; source
// and meta are extra provenance columns the trainer ignores.
type Record struct {
	Prompt   string            `json:"prompt"`
	Chosen   string            `json:"chosen"`
	Rejected string            `json:"rejected"`
	Source   string            `json:"source"`
	Meta     map[string]string `json:"meta,omitempty"`
}

// ToRecord projects a Pair into its serializable Record form.
func (p Pair) ToRecord() Record {
	return Record{
		Prompt:   p.Prompt,
		Chosen:   p.Chosen,
		Rejected: p.Rejected,
		Source:   p.Source,
		Meta:     p.Meta,
	}
}

// WriteJSONL writes one JSON Record per line and returns the number of records
// written. The writer is flushed before returning so short-lived callers do not
// lose buffered output.
func WriteJSONL(w io.Writer, pairs []Pair) (int, error) {
	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	written := 0
	for _, p := range pairs {
		if err := enc.Encode(p.ToRecord()); err != nil {
			return written, fmt.Errorf("encode dpo record: %w", err)
		}
		written++
	}
	if err := bw.Flush(); err != nil {
		return written, fmt.Errorf("flush dpo output: %w", err)
	}
	return written, nil
}
