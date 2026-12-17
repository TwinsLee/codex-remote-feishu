package feishu

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/control"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestRecallBeforeReceiveAndDelayedOriginal(t *testing.T) {
	var reads atomic.Int32
	var g *LiveGateway
	g = newReliableMessageTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		id := path.Base(r.URL.Path)
		if r.Method != "GET" {
			t.Errorf("unexpected %s", r.Method)
		}
		switch id {
		case "om_error":
			fmt.Fprint(w, `{"code":99991672,"msg":"permission denied"}`)
			return
		case "om_racing":
			g.observeRecall(&larkim.P2MessageRecalledV1{Event: &larkim.P2MessageRecalledV1Data{MessageId: &id}})
		case "om_mismatch":
			id = "om_deleted"
		}
		fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":%q,"deleted":%t}]}}`, id, id == "om_deleted")
	}, false)
	var received []string
	handler := g.filterRecalled(func(_ context.Context, a control.Action) *ActionResult {
		received = append(received, a.MessageID)
		return nil
	})
	ctx := context.Background()
	send := func(id string, at time.Time) {
		handler(ctx, control.Action{Kind: control.ActionTextMessage, GatewayID: "reliable", MessageID: id, Text: "same", Inbound: &control.ActionInboundMeta{OpenMessageID: id, MessageCreateTime: at}})
	}
	before := time.Now().Add(-time.Minute)
	id := "om_early"
	g.observeRecall(&larkim.P2MessageRecalledV1{Event: &larkim.P2MessageRecalledV1Data{MessageId: &id}})
	g.emitState(GatewayStateConnected, nil)
	if g.MessageRecalled(ctx, "different", id, true) {
		t.Fatal("cross-bot recall")
	}
	send(id, time.Time{})
	send(id, before)
	send("om_new", time.Now())
	if reads.Load() != 0 || fmt.Sprint(received) != "[om_new]" {
		t.Fatalf("normal or cached path: received=%v reads=%d", received, reads.Load())
	}
	for _, id := range []string{"om_deleted", "om_deleted", "om_live", "om_racing", "om_mismatch", "om_error"} {
		send(id, before)
	}
	if reads.Load() != 5 || fmt.Sprint(received) != "[om_new om_live om_mismatch om_error]" {
		t.Fatalf("received=%v reads=%d", received, reads.Load())
	}
	g.mu.Lock()
	g.recalls[id] = time.Now().Add(-time.Minute)
	g.mu.Unlock()
	if g.MessageRecalled(ctx, "reliable", id, false) {
		t.Fatal("expired marker still live")
	}
}

func TestRecallReactionRequiresExplicitEvidence(t *testing.T) {
	for _, tc := range []struct {
		code   int
		msg    string
		recall bool
	}{
		{230011, "The message was withdrawn.", true},
		{230001, "message not found", false},
		{230001, "message is deleted", false},
	} {
		t.Run(tc.msg, func(t *testing.T) {
			g := newReliableMessageTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"code":%d,"msg":%q}`, tc.code, tc.msg)
			}, false)
			ctx := context.Background()
			if err := g.Apply(ctx, []Operation{{Kind: OperationAddReaction, MessageID: "om_target", EmojiType: "OneSecond", GatewayID: "reliable"}}); err != nil {
				t.Fatal(err)
			}
			if g.MessageRecalled(ctx, "reliable", "om_target", false) != tc.recall {
				t.Fatalf("wrong suppression for %q", tc.msg)
			}
		})
	}
}
