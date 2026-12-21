package core

import "testing"

func TestActiveWorkExcludesInactiveWork(t *testing.T) {
	s := &Session{
		jobOrder:  []string{"active", "completed", "cancelled"},
		jobs:      map[string]*jobState{"active": {}, "completed": {ended: true}, "cancelled": {ended: true}},
		feedOrder: []*feedState{{status: feedRunning}, {status: feedRestarting}, {status: feedStopped}, {status: feedSuspended}, {status: feedFaulted}},
	}
	if got := s.ActiveWork(); got.ActiveJobs != 1 || got.ActiveFeeds != 2 || got.Running {
		t.Fatalf("activity = %+v, want one job and two feeds", got)
	}
}
