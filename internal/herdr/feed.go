package herdr

import "context"

// TerminalFeed reads one subscription. Reuse it on reconnect to compare snapshots.
type TerminalFeed func(context.Context, func(TerminalUpdate)) error

type TerminalUpdate struct {
	Changes []TerminalChange
	Gaps    map[string]TerminalInfo
	Gap     bool
	Members map[string]TerminalInfo // replacement table on membership changes, nil otherwise
}

type TerminalInfo struct {
	Parent   string
	Finished bool
}

type TerminalChange struct {
	Terminal string        `json:"terminal"`
	Machine  *string       `json:"machine"`
	Parent   *string       `json:"parent"`
	Change   string        `json:"change"`
	Status   *string       `json:"status"`
	Kind     string        `json:"kind,omitempty"`
	Exit     *TerminalExit `json:"exit,omitempty"`
}

type TerminalExit struct {
	Code   *int   `json:"code"`
	Signal *int   `json:"signal"`
	Reason string `json:"reason"`
}
