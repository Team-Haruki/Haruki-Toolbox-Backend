package background

import (
	"fmt"
	"runtime/debug"

	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// A panic only unwinds its own goroutine: no recover in the caller, in a
// middleware or in a library that started the goroutine can catch it, and an
// uncaught one ends the process with every upload and transfer job in it.
// Whoever starts a goroutine guards it, with Guard, GuardErr, a deferred
// RecoverErr or a recover of its own. Running out of memory or stack cannot be recovered at
// all and has to be prevented (see msgpackcodec.Limits).

// maxPanicValueBytes bounds how much of a panic value is logged: a library may
// panic with an error that quotes its input.
const maxPanicValueBytes = 512

// LogPanic logs a recovered panic with the stack that raised it. Call it from
// the deferred function that recovered. The logger redacts known credential
// patterns; the stack holds addresses and lengths, not contents.
func LogPanic(name string, recovered any) {
	value := fmt.Sprintf("%v", recovered)
	if len(value) > maxPanicValueBytes {
		value = value[:maxPanicValueBytes] + "..."
	}
	harukiLogger.Errorf("%s panicked: %s\n%s", name, value, debug.Stack())
}

// Guard runs task and logs a panic instead of letting it end the process.
func Guard(name string, task func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			LogPanic(name, recovered)
		}
	}()
	task()
}

// GuardErr is Guard for tasks that report an error; a panic becomes one.
func GuardErr(name string, task func() error) (err error) {
	defer RecoverErr(name, &err)
	return task()
}

// RecoverErr is GuardErr as a deferred call, for a function with a named
// result: defer background.RecoverErr("name", &err).
func RecoverErr(name string, err *error) {
	if recovered := recover(); recovered != nil {
		LogPanic(name, recovered)
		*err = fmt.Errorf("%s panicked", name)
	}
}
