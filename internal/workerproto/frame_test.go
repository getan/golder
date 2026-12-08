package workerproto

import (
	"bytes"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	want := Frame{Kind: KindRequest, Channel: ChannelTask, RequestID: "r-1", Seq: 9, Payload: []byte(`{"method":"ping"}`)}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != want.Kind || got.Channel != want.Channel || got.RequestID != want.RequestID || got.Seq != want.Seq || !bytes.Equal(got.Payload, want.Payload) {
		t.Fatalf("frame = %+v, want %+v", got, want)
	}
}

func TestFrameRejectsBadChecksum(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, Frame{Kind: KindRequest, Channel: ChannelTask, Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	data[len(data)-1] ^= 0xff
	if _, err := ReadFrame(bytes.NewReader(data)); err == nil {
		t.Fatal("expected checksum error")
	}
}
