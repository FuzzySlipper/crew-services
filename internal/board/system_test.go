package board_test

import (
	"testing"

	"crew-services/internal/board"
	"crew-services/internal/crewcli"
)

// A script outside any session writes as its producer, system/<name>, once
// crew-system has bound that address. It follows nothing and is never
// notified: nothing reads mail sent to it.
func TestASystemProducerWritesButIsNeverNotified(t *testing.T) {
	w := newWorld(t)
	w.newBoard("rusty-engine")
	canary := board.Actor{System: "system/tales-canary"}
	if _, _, err := w.svc.OpenThread(w.ctx, board.OpenThreadRequest{Actor: canary, OperationID: w.op(), Board: "rusty-engine", Title: "t", Body: "b"}); code(err) != board.CodeSessionUnbound {
		t.Fatalf("unbound producer: %v", err)
	}
	p := &crewcli.SystemProducer{Fabric: w.fabric, Name: "tales-canary"}
	if err := p.Open(w.ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.Open(w.ctx); err != nil {
		t.Fatalf("a second run: %v", err)
	}
	for name, actor := range map[string]board.Actor{
		"system with a session":    {System: "system/tales-canary", SessionAddress: w.a},
		"not a system address":     {System: "tales-canary"},
		"bound to another adapter": {System: w.a},
		"another script's address": {System: "system/other"},
	} {
		_, _, err := w.svc.OpenThread(w.ctx, board.OpenThreadRequest{Actor: actor, OperationID: w.op(), Board: "rusty-engine", Title: "t", Body: "b"})
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := w.svc.Subscribe(w.ctx, board.SubscribeRequest{Actor: board.Actor{SessionAddress: w.b}, Board: "rusty-engine"}); err != nil {
		t.Fatal(err)
	}
	post := w.thread(canary, "Canary failed", "Tales release canary: build 42 failed")
	if post.Post.Author.Kind != board.AuthorSystem || post.Post.Author.Address != "system/tales-canary" {
		t.Fatalf("author = %+v", post.Post.Author)
	}
	w.reply(board.Actor{SessionAddress: w.a}, post.Thread.ID, post.Post.ID, "looking")
	notices, err := w.svc.Notices(w.ctx, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	sawB := false
	for _, n := range notices {
		if n.Recipient.Kind == board.AuthorSystem {
			t.Fatalf("a notice to the script: %+v", n)
		}
		sawB = sawB || n.Recipient.Address == w.b
	}
	if !sawB {
		t.Fatalf("the board's subscriber heard nothing: %+v", notices)
	}
	if _, err := w.svc.Subscribe(w.ctx, board.SubscribeRequest{Actor: canary, Thread: post.Thread.ID}); code(err) != board.CodeInvalid {
		t.Fatalf("a script subscribing: %v", err)
	}
}

// Mail from a script goes to a seat as system/<name>, and a retried run with
// the same --op sends nothing new.
func TestASystemProducerSendsOnceToASeat(t *testing.T) {
	w := newWorld(t)
	w.seat("take", "rusty-engine.lead", "claude-code", w.a)
	p := &crewcli.SystemProducer{Fabric: w.fabric, Name: "tales-canary"}
	first, err := p.Send(w.ctx, "rusty-engine.lead", "canary passed", "", "run-7")
	if err != nil {
		t.Fatal(err)
	}
	again := &crewcli.SystemProducer{Fabric: w.fabric, Name: "tales-canary"}
	second, err := again.Send(w.ctx, "rusty-engine.lead", "canary passed", "", "run-7")
	if err != nil {
		t.Fatal(err)
	}
	if first.MessageID != second.MessageID || first.SenderAddress != "system/tales-canary" {
		t.Fatalf("first %+v, retry %+v", first, second)
	}
	deliveries, err := w.fabric.Mailbox(w.ctx, "rusty-engine.lead")
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %+v", deliveries)
	}
}
