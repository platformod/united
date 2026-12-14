// SPDX-License-Identifier: MPL-2.0

package hooks

import (
	"context"
	"log/slog"
	"strings"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/pocketbase/pocketbase/tools/types"
)

// mirrorLogID names the log-mirror handler so a repeated Register replaces it
// instead of stacking another forwarder.
const mirrorLogID = "unitedMirrorRequestLog"

// logMirrorMessage is the stable message of every mirrored request log line.
const logMirrorMessage = "pocketbase request"

// registerLogMirror forwards a narrow, safe subset of PocketBase request logs to
// the operational logger. A nil logger disables the mirror.
//
// The mirror never writes an audit event and never saves a log model, so a
// mirrored record cannot create another _logs row. Non-request log types and
// every field not listed in mirrorRequestLog are dropped.
func registerLogMirror(app core.App, logger *slog.Logger) {
	if logger == nil {
		return
	}

	app.OnModelCreate(core.LogsTableName).Bind(&hook.Handler[*core.ModelEvent]{
		Id: mirrorLogID,
		Func: func(e *core.ModelEvent) error {
			// Let the framework persist the record first so the mirrored line
			// describes a stored request log.
			if err := e.Next(); err != nil {
				return err
			}

			ctx := e.Context
			if ctx == nil {
				ctx = context.Background()
			}

			mirrorRequestLog(ctx, logger, e.Model)

			return nil
		},
	})
}

// mirrorRequestLog forwards one request log's safe subset. It reads only the
// listed attributes: details, every other meta key, the referer, the user agent,
// and all query strings stay out of the operational log.
func mirrorRequestLog(ctx context.Context, logger *slog.Logger, model core.Model) {
	record, ok := model.(*core.Log)
	if !ok || record == nil {
		return
	}

	data := map[string]any(record.Data)

	if logValue(data, "type") != "request" {
		return
	}

	errMessage := logValue(data, "error")

	attrs := []slog.Attr{
		slog.String("pb.type", "request"),
		slog.String("pb.method", logValue(data, "method")),
		slog.String("pb.path", logPath(logValue(data, "url"))),
		slog.Int("pb.status", logInt(data, "status")),
		slog.Float64("pb.exec_time_ms", logFloat(data, "execTime")),
		slog.String("pb.auth", logValue(data, "auth")),
		slog.String("pb.user_ip", logValue(data, "userIP")),
		slog.String("pb.remote_ip", logValue(data, "remoteIP")),
		slog.String("pb.error", errMessage),
	}

	if _, truncated := data["__pb_truncated__"]; truncated {
		attrs = append(attrs, slog.Bool("pb.truncated", true))
	}

	if requestID := logRequestID(data); requestID != "" {
		attrs = append(attrs, slog.String("request_id", requestID))
	}

	level := slog.LevelInfo
	if errMessage != "" {
		level = slog.LevelError
	}

	logger.LogAttrs(ctx, level, logMirrorMessage, attrs...)
}

// logPath returns raw without its query string.
func logPath(raw string) string {
	path, _, _ := strings.Cut(raw, "?")

	return path
}

// logRequestID returns the meta request_id when the record carries one.
func logRequestID(data map[string]any) string {
	switch meta := data["meta"].(type) {
	case map[string]any:
		return logValue(meta, "request_id")
	case types.JSONMap[any]:
		return logValue(map[string]any(meta), "request_id")
	default:
		return ""
	}
}

// logValue returns data[key] when it is a string.
func logValue(data map[string]any, key string) string {
	value, ok := data[key].(string)
	if !ok {
		return ""
	}

	return value
}

// logInt returns data[key] when it is an integer or float.
func logInt(data map[string]any, key string) int {
	switch value := data[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

// logFloat returns data[key] when it is an integer or float.
func logFloat(data map[string]any, key string) float64 {
	switch value := data[key].(type) {
	case int:
		return float64(value)
	case int64:
		return float64(value)
	case float64:
		return value
	default:
		return 0
	}
}
