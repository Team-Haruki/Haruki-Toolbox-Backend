// Package runtimeconfigtest provides settings for tests of what depends on them.
package runtimeconfigtest

import (
	"context"
	"errors"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
)

// DuringOutage returns, by what is wrong, services that have read settings once
// and cannot do so again.
func DuringOutage(t *testing.T, settings runtimeconfig.Snapshot) map[string]*runtimeconfig.Service {
	t.Helper()
	services := map[string]*runtimeconfig.Service{}
	for name, read := range map[string]func(context.Context) error{
		"the store fails":           func(context.Context) error { return errors.New("fixture outage") },
		"the store does not answer": func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
	} {
		store := &failingStore{settings: settings}
		service := runtimeconfig.New(runtimeconfig.Snapshot{}, store)
		if _, err := service.Current(t.Context()); err != nil {
			t.Fatal(err)
		}
		store.read = read
		services[name] = service
	}
	return services
}

type failingStore struct {
	settings runtimeconfig.Snapshot
	read     func(context.Context) error
}

func (s *failingStore) Load(ctx context.Context) (runtimeconfig.Snapshot, bool, error) {
	if s.read != nil {
		return runtimeconfig.Snapshot{}, false, s.read(ctx)
	}
	return s.settings, true, nil
}

func (s *failingStore) Apply(ctx context.Context, _ runtimeconfig.Update, _ runtimeconfig.Snapshot) (runtimeconfig.Snapshot, error) {
	return runtimeconfig.Snapshot{}, errors.New("the settings of this test do not change")
}
