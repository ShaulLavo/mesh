package session

// ProcessBirth is the kernel start time, in Linux ticks or Darwin timeval.
type ProcessBirth struct {
	Sec   uint64 `json:"sec,omitempty"`
	Usec  uint64 `json:"usec,omitempty"`
	Ticks uint64 `json:"ticks,omitempty"`
}

// CommandProcess identifies the PTY session leader within a reservation's boot.
type CommandProcess struct {
	PID   int
	Birth ProcessBirth
}
