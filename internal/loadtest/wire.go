package loadtest

import (
	"encoding/json"
	"path"
	"strconv"
	"strings"
	"time"
)

// deliveredMarker is one event the hub accepted: its send sequence and the
// event timestamp, used to tell a trim block from a hole in recent data.
type deliveredMarker struct {
	seq int64
	ts  time.Time
}

// wireEvent is the subset of an event the tool needs. Decoding into a small
// struct keeps a multi-megabyte tool output from being allocated twice: the
// encoder skips values the struct does not name.
type wireEvent struct {
	ID      string    `json:"id"`
	Session string    `json:"session"`
	Kind    string    `json:"kind"`
	TS      time.Time `json:"ts"`
	Data    struct {
		TranscriptPath string             `json:"transcript_path"`
		Dropped        float64            `json:"dropped"`
		Reason         string             `json:"reason"`
		Reasons        map[string]float64 `json:"reasons"`
		From           time.Time          `json:"from"`
		To             time.Time          `json:"to"`
	} `json:"data"`
}

func decodeWireEvent(payload []byte) (wireEvent, error) {
	var ev wireEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return wireEvent{}, err
	}
	return ev, nil
}

// markerSeq recovers the send sequence from a payload's transcript_path
// marker: "<root>/<session>/<seq>.jsonl".
func markerSeq(transcriptPath string) int64 {
	if transcriptPath == "" {
		return 0
	}
	base := strings.TrimSuffix(path.Base(transcriptPath), ".jsonl")
	seq, err := strconv.ParseInt(base, 10, 64)
	if err != nil || seq <= 0 {
		return 0
	}
	return seq
}
