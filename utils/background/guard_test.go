package background

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"

	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

func TestGuardKeepsThePanicInItsGoroutine(t *testing.T) {
	var out bytes.Buffer
	previous := harukiLogger.DefaultLogger
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("Test", "INFO", &out))
	defer harukiLogger.SetDefaultLogger(previous)

	var wg sync.WaitGroup
	var got error
	wg.Go(func() { Guard("first task", func() { panic(strings.Repeat("x", 4*maxPanicValueBytes)) }) })
	wg.Go(func() { got = GuardErr("second task", func() error { panic("boom") }) })
	wg.Wait()

	if got == nil || strings.Contains(got.Error(), "boom") {
		t.Fatalf("GuardErr = %v, want an error without the panic value", got)
	}
	if want := errors.New("plain"); !errors.Is(GuardErr("third task", func() error { return want }), want) {
		t.Fatal("GuardErr replaced an ordinary error")
	}
	log := out.String()
	for _, want := range []string{"first task panicked", "second task panicked: boom", "guard_test.go"} {
		if !strings.Contains(log, want) {
			t.Errorf("log misses %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, strings.Repeat("x", 2*maxPanicValueBytes)) {
		t.Error("the panic value was logged in full")
	}
}
