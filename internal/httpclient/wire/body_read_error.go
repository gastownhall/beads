package wire

// BodyReadError is a response whose status line and headers arrived and whose
// body was cut off before it was whole: the connection closed or was reset
// mid-body, an HTTP/2 stream was reset, or the client's Timeout ran out while
// the body streamed. A server or proxy that aborts an oversized response
// reaches the client as any of these, depending on the protocol and the
// platform; this type is the fact they share, that the server had already
// answered. It is returned inside a *ConnectError, and Error and Unwrap are
// the transport's own error, so existing errors.Is/As checks are unchanged.
type BodyReadError struct {
	Op string
	// Status is the status code the response's headers carried.
	Status int
	// Read is how many body bytes arrived before the failure.
	Read int64
	// Err is the transport's own error.
	Err error
}

func (e *BodyReadError) Error() string { return e.Err.Error() }

func (e *BodyReadError) Unwrap() error { return e.Err }
