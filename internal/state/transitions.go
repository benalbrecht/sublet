package state

import "fmt"

// LifecycleEvent enumerates every legal operational transition trigger for an app.
type LifecycleEvent string

const (
	EventDeployOK               LifecycleEvent = "deploy_ok"
	EventRecreateFailNoRollback LifecycleEvent = "recreate_fail_no_rollback"
	EventMaintenanceOn          LifecycleEvent = "maintenance_on"
	EventMaintenanceOff         LifecycleEvent = "maintenance_off"
	EventStop                   LifecycleEvent = "stop"
	EventStart                  LifecycleEvent = "start"
	EventRemove                 LifecycleEvent = "remove"
	EventPurgeBegin             LifecycleEvent = "purge_begin"
)

// AllStatuses returns every defined AppStatus value (used by exhaustive state-machine tests).
func AllStatuses() []AppStatus {
	return []AppStatus{
		StatusUndeployed,
		StatusRunning,
		StatusMaintenance,
		StatusStopped,
		StatusFailed,
		StatusPurging,
	}
}

// AllLifecycleEvents returns every defined LifecycleEvent value (used by exhaustive state-machine tests).
func AllLifecycleEvents() []LifecycleEvent {
	return []LifecycleEvent{
		EventDeployOK,
		EventRecreateFailNoRollback,
		EventMaintenanceOn,
		EventMaintenanceOff,
		EventStop,
		EventStart,
		EventRemove,
		EventPurgeBegin,
	}
}

type transitionKey struct {
	from  AppStatus
	event LifecycleEvent
}

type transitionRule struct {
	next func(maint bool) (AppStatus, bool)
}

func activeForMaint(maint bool) (AppStatus, bool) {
	if maint {
		return StatusMaintenance, true
	}
	return StatusRunning, false
}

// lifecycleTransitions is the single authoritative transition table for app lifecycle state.
// Any (from, event) pair absent from this table is an illegal transition.
var lifecycleTransitions = map[transitionKey]transitionRule{
	// From undeployed
	{StatusUndeployed, EventDeployOK}:               {next: activeForMaint},
	{StatusUndeployed, EventRecreateFailNoRollback}: {next: func(m bool) (AppStatus, bool) { return StatusUndeployed, m }},
	{StatusUndeployed, EventRemove}:                 {next: func(bool) (AppStatus, bool) { return StatusUndeployed, false }},
	{StatusUndeployed, EventPurgeBegin}:             {next: func(bool) (AppStatus, bool) { return StatusPurging, false }},

	// From running
	{StatusRunning, EventDeployOK}:               {next: activeForMaint},
	{StatusRunning, EventRecreateFailNoRollback}: {next: func(m bool) (AppStatus, bool) { return StatusFailed, m }},
	{StatusRunning, EventMaintenanceOn}:          {next: func(bool) (AppStatus, bool) { return StatusMaintenance, true }},
	{StatusRunning, EventMaintenanceOff}:         {next: func(bool) (AppStatus, bool) { return StatusRunning, false }},
	{StatusRunning, EventStop}:                   {next: func(m bool) (AppStatus, bool) { return StatusStopped, m }},
	{StatusRunning, EventStart}:                  {next: activeForMaint},
	{StatusRunning, EventRemove}:                 {next: func(bool) (AppStatus, bool) { return StatusUndeployed, false }},
	{StatusRunning, EventPurgeBegin}:             {next: func(bool) (AppStatus, bool) { return StatusPurging, false }},

	// From maintenance
	{StatusMaintenance, EventDeployOK}:               {next: activeForMaint},
	{StatusMaintenance, EventRecreateFailNoRollback}: {next: func(m bool) (AppStatus, bool) { return StatusFailed, m }},
	{StatusMaintenance, EventMaintenanceOn}:          {next: func(bool) (AppStatus, bool) { return StatusMaintenance, true }},
	{StatusMaintenance, EventMaintenanceOff}:         {next: func(bool) (AppStatus, bool) { return StatusRunning, false }},
	{StatusMaintenance, EventStop}:                   {next: func(m bool) (AppStatus, bool) { return StatusStopped, m }},
	{StatusMaintenance, EventStart}:                  {next: activeForMaint},
	{StatusMaintenance, EventRemove}:                 {next: func(bool) (AppStatus, bool) { return StatusUndeployed, false }},
	{StatusMaintenance, EventPurgeBegin}:             {next: func(bool) (AppStatus, bool) { return StatusPurging, false }},

	// From stopped
	{StatusStopped, EventDeployOK}:               {next: activeForMaint},
	{StatusStopped, EventRecreateFailNoRollback}: {next: func(m bool) (AppStatus, bool) { return StatusFailed, m }},
	{StatusStopped, EventStop}:                   {next: func(m bool) (AppStatus, bool) { return StatusStopped, m }},
	{StatusStopped, EventStart}:                  {next: activeForMaint},
	{StatusStopped, EventRemove}:                 {next: func(bool) (AppStatus, bool) { return StatusUndeployed, false }},
	{StatusStopped, EventPurgeBegin}:             {next: func(bool) (AppStatus, bool) { return StatusPurging, false }},

	// From failed (recreate with auto_rollback=false; web unit removed, all units stopped)
	{StatusFailed, EventDeployOK}:               {next: activeForMaint},
	{StatusFailed, EventRecreateFailNoRollback}: {next: func(m bool) (AppStatus, bool) { return StatusFailed, m }},
	{StatusFailed, EventRemove}:                 {next: func(bool) (AppStatus, bool) { return StatusUndeployed, false }},
	{StatusFailed, EventPurgeBegin}:             {next: func(bool) (AppStatus, bool) { return StatusPurging, false }},

	// From purging (only retryable purge_begin is legal until FinalizePurge deletes apps/<app>)
	{StatusPurging, EventPurgeBegin}: {next: func(bool) (AppStatus, bool) { return StatusPurging, false }},
}

// Transition evaluates whether event is legal from status and returns the resulting
// (AppStatus, maintenance) pair without mutating any state.
func Transition(from AppStatus, event LifecycleEvent, maintenance bool) (AppStatus, bool, error) {
	rule, ok := lifecycleTransitions[transitionKey{from: from, event: event}]
	if !ok {
		return from, maintenance, transitionError("", from, event)
	}
	nextStatus, nextMaint := rule.next(maintenance)
	return nextStatus, nextMaint, nil
}

// CanTransition checks whether event is legal for m's current lifecycle status.
func (m *Meta) CanTransition(event LifecycleEvent) error {
	from := m.EffectiveStatus()
	if _, ok := lifecycleTransitions[transitionKey{from: from, event: event}]; !ok {
		return transitionError(m.App, from, event)
	}
	return nil
}

// Apply validates and commits a lifecycle transition to m.Status and m.Maintenance atomically.
func (m *Meta) Apply(event LifecycleEvent) error {
	from := m.EffectiveStatus()
	rule, ok := lifecycleTransitions[transitionKey{from: from, event: event}]
	if !ok {
		return transitionError(m.App, from, event)
	}
	m.Status, m.Maintenance = rule.next(m.Maintenance)
	return nil
}

func transitionError(app string, from AppStatus, event LifecycleEvent) error {
	label := "app"
	if app != "" {
		label = fmt.Sprintf("app %q", app)
	}
	switch from {
	case StatusUndeployed:
		return fmt.Errorf("%s has not been deployed yet", label)
	case StatusStopped:
		if app != "" {
			return fmt.Errorf("%s is stopped (run `sublet start %s` first)", label, app)
		}
		return fmt.Errorf("%s is stopped (run `sublet start` first)", label)
	case StatusFailed:
		if app != "" {
			return fmt.Errorf("%s is in failed state with no active web unit on disk; redeploy a fix or run `sublet rollback %s`", label, app)
		}
		return fmt.Errorf("%s is in failed state with no active web unit on disk; redeploy a fix or run `sublet rollback`", label)
	case StatusPurging:
		if app != "" {
			return fmt.Errorf("%s is currently being purged (retry `sublet rm --purge-data %s` to finish cleanup)", label, app)
		}
		return fmt.Errorf("%s is currently being purged (retry `sublet rm --purge-data` to finish cleanup)", label)
	default:
		return fmt.Errorf("invalid transition %q from state %q for %s", event, from, label)
	}
}
