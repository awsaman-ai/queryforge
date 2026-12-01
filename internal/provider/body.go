package provider

import (
	"errors"
	"fmt"
	"io"
)

// maxResponseBytes bounds one reply. A model answer is a few kilobytes; nothing
// legitimate approaches this, and an endpoint that streams without end would
// otherwise be read into memory until the process dies (BUG-25).
const maxResponseBytes = 8 << 20

var errResponseTooLarge = errors.New("response exceeded the size limit")

// readBody reads at most maxResponseBytes. On overflow it returns what it read
// together with errResponseTooLarge, so an error status can still be classified
// from the start of its body.
func readBody(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err == nil && len(data) > maxResponseBytes {
		return data[:maxResponseBytes], errResponseTooLarge
	}
	return data, err
}

// tooLargeDetail is the message for an oversized successful reply.
func tooLargeDetail() string {
	return fmt.Sprintf("response exceeded %d MB", maxResponseBytes>>20)
}
