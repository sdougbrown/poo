package protocol

const MethodObserveUpdate = "observe/update"

// ObserveUpdate replaces the receiver's entire list of visible sessions.
type ObserveUpdate struct {
	Sessions []Activity `json:"sessions"`
}

// Activity lists the only fields an observer can read.
type Activity struct {
	SessionID          string `json:"session_id"`
	Name               string `json:"name,omitempty"`
	WorkingDir         string `json:"working_dir"`
	Model              string `json:"model"`
	Admission          string `json:"admission"`
	RunID              string `json:"run_id,omitempty"`
	Phase              string `json:"phase,omitempty"`
	PendingPermissions int    `json:"pending_permissions"`
}

// Activity projects the same live state for sibling views and observers.
func (l LiveState) Activity() Activity {
	row := Activity{
		SessionID: l.Session.ID, Name: l.Session.Name, WorkingDir: l.Session.WorkingDir,
		Model: l.Model.Chat, Admission: l.Admission, PendingPermissions: len(l.Asks),
	}
	if l.Run != nil {
		row.RunID, row.Phase = l.Run.ID, l.Run.Phase
	}
	return row
}
