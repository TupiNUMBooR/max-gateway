// logger.go
package logger

import (
	"fmt"
	"os"
	"time"
)

var debugLogs = os.Getenv("DEBUG_LOGS") == "true"

func DebugEnabled() bool { return debugLogs }

func Debug(format string, args ...any) {
	if debugLogs {
		logf("[DEBUG] "+format, args...)
	}
}

func Info(format string, args ...any) {
	logf(format, args...)
}

func Warn(format string, args ...any) {
	logf("[WARN] "+format, args...)
}

func Error(format string, args ...any) {
	logf("[ERROR] "+format, args...)
}

func Success(format string, args ...any) {
	logf("[SUCCESS] "+format, args...)
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[%s] %s\n", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), fmt.Sprintf(format, args...))
}
