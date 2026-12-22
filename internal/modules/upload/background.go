package upload

import (
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// inlineAudit returns the dependencies for an upload made from inside a
// background task: the upload's audit entry is written before HandleUpload
// returns, while its pushes stay tasks of their own.
func inlineAudit(dependencies Dependencies) Dependencies {
	tasks := dependencies.BackgroundTasks
	if dependencies.PushTasks == nil {
		dependencies.PushTasks = tasks
	}
	dependencies.BackgroundTasks = harukiBackground.InlineRunner{Shutdown: harukiBackground.ShutdownSignal(tasks)}
	return dependencies
}

// startBackgroundTask preserves detached behavior for standalone/test upload
// helpers that have no application runner. Production always injects a runner;
// rejection there is logged because silently dropping persisted follow-up work
// would hide a lifecycle wiring error.
func startBackgroundTask(runner harukiBackground.Runner, logger *harukiLogger.Logger, name string, task func()) bool {
	if task == nil {
		return false
	}
	if runner == nil {
		go harukiBackground.Guard("background task "+name, task)
		return true
	}
	if runner.Go(name, task) {
		return true
	}
	if logger != nil {
		logger.Warnf("Background task %q rejected because application shutdown is draining uploads", name)
	} else {
		harukiLogger.Warnf("Background task %q rejected because application shutdown is draining uploads", name)
	}
	return false
}
