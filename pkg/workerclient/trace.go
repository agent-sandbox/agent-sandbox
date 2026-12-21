package workerclient

import (
	"context"
	"net/http/httptrace"
)

// withConnTrace sets *sent once a connection is obtained, so callers can tell
// "never reached the Workerlet" from "outcome unknown".
func withConnTrace(ctx context.Context, sent *bool) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { *sent = true },
	})
}
