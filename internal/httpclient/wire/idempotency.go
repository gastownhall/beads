// Contributed by gascity from bd-enterprise (internal/httpclient/wire/ent_idempotency.go@b5794e35)
// to OSS beads under the MIT license.
// The Idempotency-Key a resent mutation carries; stampRequest (client.go)
// calls stampIdempotencyKey on every request.
package wire

import (
	"context"
	"fmt"
	"net/http"
)

// IdempotencyKeyHeader is the request header a caller that may RESEND a
// mutation names it with (E3 D17, bd-wire.md §3.4 "Retries"). The hosted
// gateway stores the first answer under the key and replays it to a retry
// carrying the same key, so the retried request's report stays exact; a bd
// serve reached directly ignores the header, and the retry is then safe only
// because the operation itself is state-idempotent — which is why the one
// caller that sets it today is the `bd import` chunk loop (import_http.go),
// whose chunks are upserts.
const IdempotencyKeyHeader = "Idempotency-Key"

// maxIdempotencyKeyLen bounds the key: the hosted gateway's own bound
// (beads-team-server v0gw.MaxIdempotencyKeyLen; https-path.md §6,
// "Idempotency-Key (≤255, visible ASCII)"). A key is an invocation id plus a
// phase and a chunk number, far below it.
const maxIdempotencyKeyLen = 255

type idempotencyKeyContext struct{}

// WithIdempotencyKey returns a context whose MUTATING requests carry key in the
// Idempotency-Key header. A GET never carries it: a read is idempotent by its
// method, and the gateway's replay store is for mutations.
//
// It rides the context rather than a Request member because the request is
// built inside a role (httpImporter.ImportBatch), whose issueops contract has
// no transport members — and must not grow one for a header only the HTTPS leg
// has.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKeyContext{}, key)
}

// IdempotencyKeyFrom is the key ctx carries, or "".
func IdempotencyKeyFrom(ctx context.Context) string {
	key, _ := ctx.Value(idempotencyKeyContext{}).(string)
	return key
}

// stampIdempotencyKey sets the header on a mutating request whose context
// carries a key, refusing a key the gateway would refuse rather than sending a
// request the caller believes is protected and is not: at most
// maxIdempotencyKeyLen bytes, every one visible ASCII (0x21-0x7E). That is the
// gateway's rule (v0gw.ParseIdempotencyKey answers anything else with a 400),
// and it is narrower than what a header can carry: a space, a tab or a byte
// past 0x7E is a legal header value the gateway refuses.
func stampIdempotencyKey(ctx context.Context, op string, req *http.Request) error {
	key := IdempotencyKeyFrom(ctx)
	if key == "" || req.Method == http.MethodGet || req.Method == http.MethodHead {
		return nil
	}
	if !validIdempotencyKey(key) {
		return fmt.Errorf("%s: the Idempotency-Key %q is not 1 to %d visible ASCII characters", op, key, maxIdempotencyKeyLen)
	}
	req.Header.Set(IdempotencyKeyHeader, key)
	return nil
}

// validIdempotencyKey reports whether key is a value the gateway admits.
func validIdempotencyKey(key string) bool {
	if key == "" || len(key) > maxIdempotencyKeyLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}
