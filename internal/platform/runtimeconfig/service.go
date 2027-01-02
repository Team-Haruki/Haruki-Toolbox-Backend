package runtimeconfig

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

const defaultStoreTimeout = 500 * time.Millisecond
const maxConcurrentRefreshes = 16

// ErrRefreshBusy reports that Current returned its last published snapshot.
var ErrRefreshBusy = errors.New("runtime configuration refresh is busy")

// ErrNeverLoaded is part of an error of Current when its snapshot is the one
// from the start of the process, because the store has not given one yet.
var ErrNeverLoaded = errors.New("runtime configuration was never loaded")
var errRuntimeConfigVersionRegressed = errors.New("runtime configuration version regressed")

// Update describes a partial runtime configuration update. Nil fields retain
// their current values.
type Update struct {
	AllowedKeys         *[]string
	PrivateAPIToken     *string
	PrivateAPIUserAgent *string
	WebhookEnabled      *bool
	// OAuth2DeviceFlowEnabled is the runtime switch of the device flow.
	OAuth2DeviceFlowEnabled *bool
	// DiagnosticsEnabled opens and closes the diagnostics listener.
	DiagnosticsEnabled      *bool
	ConnectionsMode         *string
	ConnectionsTrialUserIDs *[]string
	// LegacyGrantsEndAt points to nil to remove the date.
	LegacyGrantsEndAt **time.Time
}

// Modes of Connections. Every other value counts as ConnectionsOff.
const (
	ConnectionsOff   = "off"
	ConnectionsTrial = "trial"
	ConnectionsOn    = "on"
)

// Connections decides for whom the connections (internal/platform/connections)
// replace the grants to social accounts. A missing Mode is off, like that of a
// newer version of the backend. Each setting is a member of the stored snapshot
// of its own, so that a change of one cannot undo a change of another.
type Connections struct {
	Mode string `json:"connectionsMode,omitzero"`
	// TrialUserIDs are the users that ConnectionsTrial is on for.
	TrialUserIDs []string `json:"connectionsTrialUserIds,omitzero"`
	// LegacyGrantsEndAt is when grants to bot users stop working unless the bot
	// user has confirmed them; nil means never.
	LegacyGrantsEndAt *time.Time `json:"legacyGrantsEndAt,omitzero"`
}

// Snapshot is the persisted runtime configuration contract. Its JSON field
// names match the legacy Redis payload imported during the offline cutover.
type Snapshot struct {
	Version uint64 `json:"_version,omitzero"`
	// AllowedKeys keeps the persisted name `publicApiAllowedKeys`.
	AllowedKeys         []string `json:"publicApiAllowedKeys"`
	PrivateAPIToken     string   `json:"privateApiToken"`
	PrivateAPIUserAgent string   `json:"privateApiUserAgent"`
	WebhookEnabled      *bool    `json:"webhookEnabled,omitzero"`
	// OAuth2DeviceFlowEnabled nil means OFF, unlike WebhookEnabled: the switch
	// fails closed when the field is lost (a seed snapshot from startup config,
	// a write by an older binary, Redis losing a recent PUT false), so a switch
	// turned off during an incident is never silently turned back on.
	OAuth2DeviceFlowEnabled *bool `json:"oauth2DeviceFlowEnabled,omitzero"`
	// DiagnosticsEnabled nil means OFF as well.
	DiagnosticsEnabled *bool `json:"diagnosticsEnabled,omitzero"`
	Connections
}

// Store distributes mutable settings between backend instances.
type Store interface {
	Load(ctx context.Context) (Snapshot, bool, error)
	// Apply atomically merges update into the persisted snapshot and returns
	// the value that was committed. When no persisted snapshot exists,
	// fallback is used as the initial value.
	Apply(ctx context.Context, update Update, fallback Snapshot) (Snapshot, error)
}

// Service owns mutable runtime settings. Startup configuration remains
// immutable and is only used to seed this service at the composition root.
type Service struct {
	writeMu sync.Mutex
	mu      sync.RWMutex
	current Snapshot
	loaded  bool // current came from the store
	store   Store
	timeout time.Duration
	readers chan struct{}
}

func New(initial Snapshot, store Store) *Service {
	return &Service{
		current: cloneSnapshot(initial),
		store:   store,
		timeout: defaultStoreTimeout,
		readers: make(chan struct{}, maxConcurrentRefreshes),
	}
}

// Current returns the latest distributed snapshot. A store failure leaves the
// last usable in-process snapshot intact and is returned to the caller, with
// ErrNeverLoaded if that snapshot is not one of the store.
func (s *Service) Current(ctx context.Context) (Snapshot, error) {
	return s.readCurrent(ctx, false)
}

// CurrentForAuthentication waits within the store deadline for its own read.
// An unavailable store never supplies credentials from the local snapshot.
func (s *Service) CurrentForAuthentication(ctx context.Context) (Snapshot, error) {
	snapshot, err := s.readCurrent(ctx, true)
	if err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

func (s *Service) readCurrent(ctx context.Context, waitForSlot bool) (Snapshot, error) {
	if s == nil {
		return Snapshot{}, nil
	}
	if s.store == nil {
		return s.localSnapshot(), nil
	}
	wait, cancel := s.storeContext(ctx)
	defer cancel()
	if err := wait.Err(); err != nil {
		return s.lastKnown(err)
	}
	if waitForSlot {
		select {
		case s.readers <- struct{}{}:
		case <-wait.Done():
			return Snapshot{}, wait.Err()
		}
	} else {
		select {
		case s.readers <- struct{}{}:
		default:
			return s.lastKnown(ErrRefreshBusy)
		}
	}
	defer func() { <-s.readers }()
	if err := wait.Err(); err != nil {
		return s.lastKnown(err)
	}
	// Start a fresh store read for the request so an earlier lookup cannot
	// authorize a request that began after a rotation on another replica.
	knownVersion := s.localVersion()
	latest, found, err := s.store.Load(wait)
	if err != nil {
		return s.lastKnown(err)
	}
	if !found {
		if waitForSlot && (knownVersion > 0 || latest.Version > 0) {
			return Snapshot{}, errMissingRuntimeConfiguration
		}
		return s.localSnapshot(), nil
	}
	if waitForSlot && latest.Version < knownVersion {
		return Snapshot{}, errRuntimeConfigVersionRegressed
	}
	return s.publish(latest), nil
}

func (s *Service) lastKnown(err error) (Snapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.loaded {
		err = errors.Join(ErrNeverLoaded, err)
	}
	return cloneSnapshot(s.current), err
}

// Update applies and persists a partial update before publishing it locally.
// This retains the previous fail-closed behavior: when persistence fails, the
// in-process snapshot is not changed.
func (s *Service) Update(ctx context.Context, update Update) error {
	if s == nil {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	next := s.localSnapshot()
	if s.store != nil {
		storeCtx, cancel := s.storeContext(ctx)
		committed, err := s.store.Apply(storeCtx, update, next)
		cancel()
		if err != nil {
			return err
		}
		next = committed
	} else {
		applyUpdate(&next, update)
	}
	s.publish(next)
	return nil
}

func (s *Service) publish(snapshot Snapshot) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loaded = true
	if snapshot.Version >= s.current.Version {
		s.current = cloneSnapshot(snapshot)
	}
	return cloneSnapshot(s.current)
}

func (s *Service) storeContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	timeout := s.timeout
	if timeout <= 0 {
		timeout = defaultStoreTimeout
	}
	return context.WithTimeout(parent, timeout)
}

func (s *Service) localSnapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneSnapshot(s.current)
}

func (s *Service) localVersion() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current.Version
}

func applyUpdate(snapshot *Snapshot, update Update) {
	if update.AllowedKeys != nil {
		snapshot.AllowedKeys = append([]string(nil), (*update.AllowedKeys)...)
	}
	if update.PrivateAPIToken != nil {
		snapshot.PrivateAPIToken = *update.PrivateAPIToken
	}
	if update.PrivateAPIUserAgent != nil {
		snapshot.PrivateAPIUserAgent = *update.PrivateAPIUserAgent
	}
	if update.WebhookEnabled != nil {
		enabled := *update.WebhookEnabled
		snapshot.WebhookEnabled = &enabled
	}
	if update.OAuth2DeviceFlowEnabled != nil {
		enabled := *update.OAuth2DeviceFlowEnabled
		snapshot.OAuth2DeviceFlowEnabled = &enabled
	}
	if update.DiagnosticsEnabled != nil {
		snapshot.DiagnosticsEnabled = new(*update.DiagnosticsEnabled)
	}
	if update.ConnectionsMode != nil {
		snapshot.Connections.Mode = *update.ConnectionsMode
	}
	if update.ConnectionsTrialUserIDs != nil {
		snapshot.Connections.TrialUserIDs = slices.Clone(*update.ConnectionsTrialUserIDs)
	}
	if update.LegacyGrantsEndAt != nil {
		snapshot.Connections.LegacyGrantsEndAt = clonePointer(*update.LegacyGrantsEndAt)
	}
}

// OAuth2DeviceFlowSwitchOn reports the runtime device-flow switch; a missing
// field is off.
func (s Snapshot) OAuth2DeviceFlowSwitchOn() bool {
	return s.OAuth2DeviceFlowEnabled != nil && *s.OAuth2DeviceFlowEnabled
}

// DiagnosticsSwitchOn reports the switch of the diagnostics listener; a missing
// field is off.
func (s Snapshot) DiagnosticsSwitchOn() bool {
	return s.DiagnosticsEnabled != nil && *s.DiagnosticsEnabled
}

// ConnectionSettings returns the settings of the connections with one of the
// three modes.
func (s Snapshot) ConnectionSettings() Connections {
	settings := s.Connections.clone()
	if settings.Mode != ConnectionsTrial && settings.Mode != ConnectionsOn {
		settings.Mode = ConnectionsOff
	}
	return settings
}

func (c Connections) clone() Connections {
	c.TrialUserIDs = slices.Clone(c.TrialUserIDs)
	c.LegacyGrantsEndAt = clonePointer(c.LegacyGrantsEndAt)
	return c
}

func clonePointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return new(*p)
}

func cloneSnapshot(snapshot Snapshot) Snapshot {
	snapshot.AllowedKeys = append([]string(nil), snapshot.AllowedKeys...)
	if snapshot.WebhookEnabled != nil {
		enabled := *snapshot.WebhookEnabled
		snapshot.WebhookEnabled = &enabled
	}
	if snapshot.OAuth2DeviceFlowEnabled != nil {
		enabled := *snapshot.OAuth2DeviceFlowEnabled
		snapshot.OAuth2DeviceFlowEnabled = &enabled
	}
	if snapshot.DiagnosticsEnabled != nil {
		snapshot.DiagnosticsEnabled = new(*snapshot.DiagnosticsEnabled)
	}
	snapshot.Connections = snapshot.Connections.clone()
	return snapshot
}
