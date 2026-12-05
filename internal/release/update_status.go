package release

// UpdateStatus is the daemon's current or most recent signed update.
type UpdateStatus struct {
	Phase  string `json:"phase,omitempty"`
	Result string `json:"result,omitempty"`
	Tag    string `json:"tag"`
	Reason string `json:"reason,omitempty"`
}
