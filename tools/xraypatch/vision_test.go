package main

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/proxy"
)

// Run with -race and the generated module replacement. Both Vision directions
// inspect the first few buffers of one connection, even for an XUDP stream.
func TestVisionConcurrentDetection(t *testing.T) {
	ctx := context.Background()
	state := proxy.NewTrafficState(make([]byte, 16))
	reader := proxy.NewVisionReader(buf.NewReader(bytes.NewReader([]byte("response"))), state, false, ctx, nil, nil, nil, nil)
	writer := proxy.NewVisionWriter(buf.NewWriter(io.Discard), state, true, ctx, nil, nil, nil)
	done := make(chan error, 1)
	go func() {
		data, err := reader.ReadMultiBuffer()
		buf.ReleaseMulti(data)
		done <- err
	}()
	b := buf.New()
	_, _ = b.Write([]byte("request"))
	if err := writer.WriteMultiBuffer(buf.MultiBuffer{b}); err != nil {
		t.Error(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := state.NumberOfPacketToFilter; n != 6 {
		t.Fatalf("expected both buffers to be counted, remaining %d", n)
	}
}
