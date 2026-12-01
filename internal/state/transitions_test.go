package state

import "testing"

func TestLifecycleTransitionMatrixExhaustive(t *testing.T) {
	type cell struct {
		wantOK    bool
		wantState AppStatus
	}

	// Exhaustive 6 x 8 specification of every (status, event) transition with maintenance=false.
	matrix := map[transitionKey]cell{
		// undeployed
		{StatusUndeployed, EventDeployOK}:               {true, StatusRunning},
		{StatusUndeployed, EventRecreateFailNoRollback}: {true, StatusUndeployed},
		{StatusUndeployed, EventMaintenanceOn}:          {false, StatusUndeployed},
		{StatusUndeployed, EventMaintenanceOff}:         {false, StatusUndeployed},
		{StatusUndeployed, EventStop}:                   {false, StatusUndeployed},
		{StatusUndeployed, EventStart}:                  {false, StatusUndeployed},
		{StatusUndeployed, EventRemove}:                 {true, StatusUndeployed},
		{StatusUndeployed, EventPurgeBegin}:             {true, StatusPurging},

		// running
		{StatusRunning, EventDeployOK}:               {true, StatusRunning},
		{StatusRunning, EventRecreateFailNoRollback}: {true, StatusFailed},
		{StatusRunning, EventMaintenanceOn}:          {true, StatusMaintenance},
		{StatusRunning, EventMaintenanceOff}:         {true, StatusRunning},
		{StatusRunning, EventStop}:                   {true, StatusStopped},
		{StatusRunning, EventStart}:                  {true, StatusRunning},
		{StatusRunning, EventRemove}:                 {true, StatusUndeployed},
		{StatusRunning, EventPurgeBegin}:             {true, StatusPurging},

		// maintenance
		{StatusMaintenance, EventDeployOK}:               {true, StatusRunning}, // with maint=false; tested with maint=true below
		{StatusMaintenance, EventRecreateFailNoRollback}: {true, StatusFailed},
		{StatusMaintenance, EventMaintenanceOn}:          {true, StatusMaintenance},
		{StatusMaintenance, EventMaintenanceOff}:         {true, StatusRunning},
		{StatusMaintenance, EventStop}:                   {true, StatusStopped},
		{StatusMaintenance, EventStart}:                  {true, StatusRunning},
		{StatusMaintenance, EventRemove}:                 {true, StatusUndeployed},
		{StatusMaintenance, EventPurgeBegin}:             {true, StatusPurging},

		// stopped
		{StatusStopped, EventDeployOK}:               {true, StatusRunning},
		{StatusStopped, EventRecreateFailNoRollback}: {true, StatusFailed},
		{StatusStopped, EventMaintenanceOn}:          {false, StatusStopped},
		{StatusStopped, EventMaintenanceOff}:         {false, StatusStopped},
		{StatusStopped, EventStop}:                   {true, StatusStopped},
		{StatusStopped, EventStart}:                  {true, StatusRunning},
		{StatusStopped, EventRemove}:                 {true, StatusUndeployed},
		{StatusStopped, EventPurgeBegin}:             {true, StatusPurging},

		// failed
		{StatusFailed, EventDeployOK}:               {true, StatusRunning},
		{StatusFailed, EventRecreateFailNoRollback}: {true, StatusFailed},
		{StatusFailed, EventMaintenanceOn}:          {false, StatusFailed},
		{StatusFailed, EventMaintenanceOff}:         {false, StatusFailed},
		{StatusFailed, EventStop}:                   {false, StatusFailed},
		{StatusFailed, EventStart}:                  {false, StatusFailed},
		{StatusFailed, EventRemove}:                 {true, StatusUndeployed},
		{StatusFailed, EventPurgeBegin}:             {true, StatusPurging},

		// purging
		{StatusPurging, EventDeployOK}:               {false, StatusPurging},
		{StatusPurging, EventRecreateFailNoRollback}: {false, StatusPurging},
		{StatusPurging, EventMaintenanceOn}:          {false, StatusPurging},
		{StatusPurging, EventMaintenanceOff}:         {false, StatusPurging},
		{StatusPurging, EventStop}:                   {false, StatusPurging},
		{StatusPurging, EventStart}:                  {false, StatusPurging},
		{StatusPurging, EventRemove}:                 {false, StatusPurging},
		{StatusPurging, EventPurgeBegin}:             {true, StatusPurging},
	}

	// Ensure every defined (status, event) pair is explicitly covered by the matrix above.
	for _, st := range AllStatuses() {
		for _, ev := range AllLifecycleEvents() {
			k := transitionKey{from: st, event: ev}
			want, ok := matrix[k]
			if !ok {
				t.Fatalf("missing test expectation for (%s, %s) — update TestLifecycleTransitionMatrixExhaustive", st, ev)
			}
			m := &Meta{App: "demo", Status: st, ActiveImage: "img:v1"}
			if st == StatusUndeployed {
				m.ActiveImage = ""
			}
			canErr := m.CanTransition(ev)
			applyErr := m.Apply(ev)
			if want.wantOK {
				if canErr != nil || applyErr != nil {
					t.Errorf("(%s, %s): expected success, got can=%v apply=%v", st, ev, canErr, applyErr)
				}
				if m.Status != want.wantState {
					t.Errorf("(%s, %s): got status %q, want %q", st, ev, m.Status, want.wantState)
				}
			} else {
				if canErr == nil || applyErr == nil {
					t.Errorf("(%s, %s): expected error, got can=%v apply=%v", st, ev, canErr, applyErr)
				}
				if m.Status != st {
					t.Errorf("(%s, %s): rejected transition mutated status to %q", st, ev, m.Status)
				}
			}
		}
	}

	// Verify maintenance flag preservation across stop -> start, deploy, and fail -> redeploy, and reset on remove/purge_begin.
	m := &Meta{App: "demo", Status: StatusRunning, ActiveImage: "img:v1"}
	if err := m.Apply(EventMaintenanceOn); err != nil || m.Status != StatusMaintenance || !m.Maintenance {
		t.Fatalf("maint on: %+v err=%v", m, err)
	}
	if err := m.Apply(EventStop); err != nil || m.Status != StatusStopped || !m.Maintenance {
		t.Fatalf("stop in maint: %+v err=%v", m, err)
	}
	if err := m.Apply(EventStart); err != nil || m.Status != StatusMaintenance || !m.Maintenance {
		t.Fatalf("start restores maint: %+v err=%v", m, err)
	}
	if err := m.Apply(EventRecreateFailNoRollback); err != nil || m.Status != StatusFailed || !m.Maintenance {
		t.Fatalf("fail preserves maint flag: %+v err=%v", m, err)
	}
	if err := m.Apply(EventDeployOK); err != nil || m.Status != StatusMaintenance || !m.Maintenance {
		t.Fatalf("redeploy after fail restores maint: %+v err=%v", m, err)
	}
	if err := m.Apply(EventRemove); err != nil || m.Status != StatusUndeployed || m.Maintenance {
		t.Fatalf("remove resets maint: %+v err=%v", m, err)
	}
	if err := m.Apply(EventPurgeBegin); err != nil || m.Status != StatusPurging || m.Maintenance {
		t.Fatalf("purge_begin sets purging: %+v err=%v", m, err)
	}
}
