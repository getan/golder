package larkmcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestChatHistoryUserIDReportsP2P(t *testing.T) {
	f := &fakeRunner{}
	p := New(Config{}, f)
	r := p.Call(context.Background(), "chat_history", json.RawMessage(`{"options":{"user_id":"ou_peer"}}`))
	if !r.OK {
		t.Fatalf("chat_history failed: %+v", r)
	}
	data, _ := r.Data.(map[string]any)
	if data["chat_type"] != "p2p" {
		t.Fatalf("chat_type = %v, want p2p", data["chat_type"])
	}
	partner, _ := data["chat_partner"].(map[string]any)
	if partner["open_id"] != "ou_peer" {
		t.Fatalf("chat_partner = %v, want open_id ou_peer", data["chat_partner"])
	}
	if len(f.calls) != 1 {
		t.Fatalf("user_id path should not need an extra lookup: calls=%v", f.calls)
	}
}

func TestChatHistoryChatIDResolvesGroup(t *testing.T) {
	f := &fakeRunner{fn: func(_ string, args []string, _ []byte) (Output, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "im chats get") {
			return Output{Stdout: []byte(`{"ok":true,"identity":"user","data":{"chat_mode":"group"}}`)}, nil
		}
		return Output{Stdout: []byte(`{"ok":true,"identity":"user","data":{"messages":[]}}`)}, nil
	}}
	p := New(Config{}, f)
	r := p.Call(context.Background(), "chat_history", json.RawMessage(`{"options":{"chat_id":"oc_group"}}`))
	if !r.OK {
		t.Fatalf("chat_history failed: %+v", r)
	}
	data, _ := r.Data.(map[string]any)
	if data["chat_type"] != "group" {
		t.Fatalf("chat_type = %v, want group", data["chat_type"])
	}
	if _, present := data["chat_partner"]; present {
		t.Fatalf("group chat must not carry chat_partner: %v", data["chat_partner"])
	}
}

func TestChatHistoryChatIDResolvesP2PPartner(t *testing.T) {
	f := &fakeRunner{fn: func(_ string, args []string, _ []byte) (Output, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "im chats get"):
			return Output{Stdout: []byte(`{"ok":true,"identity":"user","data":{"chat_mode":"p2p"}}`)}, nil
		case strings.Contains(joined, "im +chat-members-list"):
			return Output{Stdout: []byte(`{"ok":true,"identity":"user","data":{"users":[{"member_id":"ou_self","name":"Me"},{"member_id":"ou_peer","name":"史路远"}]}}`)}, nil
		case strings.HasPrefix(joined, "auth status"):
			return Output{Stdout: []byte(`{"identities":{"user":{"openId":"ou_self"}}}`)}, nil
		}
		return Output{Stdout: []byte(`{"ok":true,"identity":"user","data":{"messages":[]}}`)}, nil
	}}
	p := New(Config{}, f)
	r := p.Call(context.Background(), "chat_history", json.RawMessage(`{"options":{"chat_id":"oc_p2p"}}`))
	if !r.OK {
		t.Fatalf("chat_history failed: %+v", r)
	}
	data, _ := r.Data.(map[string]any)
	if data["chat_type"] != "p2p" {
		t.Fatalf("chat_type = %v, want p2p", data["chat_type"])
	}
	partner, _ := data["chat_partner"].(map[string]any)
	if partner["open_id"] != "ou_peer" || partner["name"] != "史路远" {
		t.Fatalf("chat_partner = %v, want ou_peer / 史路远", data["chat_partner"])
	}
}

func TestChatHistoryEnrichmentFailureKeepsRead(t *testing.T) {
	f := &fakeRunner{fn: func(_ string, args []string, _ []byte) (Output, error) {
		if strings.Contains(strings.Join(args, " "), "im chats get") {
			return Output{Stdout: []byte(`{"ok":false,"identity":"user","error":{"message":"missing scope"}}`)}, nil
		}
		return Output{Stdout: []byte(`{"ok":true,"identity":"user","data":{"messages":[]}}`)}, nil
	}}
	p := New(Config{}, f)
	r := p.Call(context.Background(), "chat_history", json.RawMessage(`{"options":{"chat_id":"oc_unknown"}}`))
	if !r.OK {
		t.Fatalf("enrichment failure must not fail the message read: %+v", r)
	}
	data, _ := r.Data.(map[string]any)
	if _, present := data["chat_type"]; present {
		t.Fatalf("chat_type should be omitted when it cannot be resolved: %v", data["chat_type"])
	}
}
