package diagnostics

import "context"

type ctxKey uint8

const (
	ctxKeyRequestID ctxKey = iota + 1
	ctxKeyOperationID
	ctxKeyOperationTracker
)

// WithRequestID attaches an opaque server-generated requestId to ctx.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	if ctx == nil || requestID == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyRequestID, requestID)
}

// RequestIDFromContext returns the server-generated requestId if present.
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyRequestID).(string)
	return v
}

// WithOperation attaches an active OperationTracker (and its operationId) to ctx.
func WithOperation(ctx context.Context, op *OperationTracker) context.Context {
	if ctx == nil || op == nil {
		return ctx
	}
	ctx = context.WithValue(ctx, ctxKeyOperationTracker, op)
	ctx = context.WithValue(ctx, ctxKeyOperationID, op.ID())
	return ctx
}

// OperationFromContext returns the active OperationTracker from ctx, or nil if absent.
func OperationFromContext(ctx context.Context) *OperationTracker {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(ctxKeyOperationTracker).(*OperationTracker)
	return v
}

// OperationIDFromContext returns the active operationId from ctx, or empty string if absent.
func OperationIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(ctxKeyOperationID).(string); ok && v != "" {
		return v
	}
	if op := OperationFromContext(ctx); op != nil {
		return op.ID()
	}
	return ""
}

// CopyCorrelation copies only diagnostic correlation values (operation tracker,
// operationId, and requestId) from src onto dst without inheriting src's
// cancellation or deadline.
func CopyCorrelation(dst, src context.Context) context.Context {
	if dst == nil || src == nil {
		return dst
	}
	if reqID := RequestIDFromContext(src); reqID != "" {
		dst = WithRequestID(dst, reqID)
	}
	if op := OperationFromContext(src); op != nil {
		dst = WithOperation(dst, op)
	} else if opID := OperationIDFromContext(src); opID != "" {
		dst = context.WithValue(dst, ctxKeyOperationID, opID)
	}
	return dst
}
