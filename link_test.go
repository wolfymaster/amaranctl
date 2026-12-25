package main

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLink simulates the lights behind a mesh link.
type fakeLink struct {
	mu       sync.Mutex
	levels   map[uint16]int // tenths of a percent
	sent     []command
	replies  chan meshReply
	dead     bool
	failSend bool // alive until the first send, which fails and kills the link
	closed   bool
}

func newFakeLink(levels map[uint16]int) *fakeLink {
	return &fakeLink{levels: levels, replies: make(chan meshReply, 64)}
}

func fakeReply(src uint16, level int) meshReply {
	low := uint64(1<<8) | uint64(level&3)<<62
	return meshReply{src, cat([]byte{opTelinkCmd}, statusPayload(low, byte(level>>2), 0x82))}
}

func (f *fakeLink) send(dst uint16, params []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSend {
		f.failSend, f.dead = false, true
	}
	if f.dead {
		return errLinkDropped
	}
	f.sent = append(f.sent, command{dst, params})
	if level, ok := f.levels[dst]; ok {
		switch {
		case reflect.DeepEqual(params, telinkStatusRequest()):
			select {
			case f.replies <- fakeReply(dst, level):
			default:
			}
		case params[9] == 0x8F:
			f.levels[dst] = int(params[8])<<2 | int(params[7])>>6
		}
	}
	return nil
}

func (f *fakeLink) inbox() <-chan meshReply { return f.replies }

func (f *fakeLink) alive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.dead
}

func (f *fakeLink) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		panic("link closed twice") // the real one can't take it
	}
	f.closed = true
}

func TestSendOnRepeatsEachCommand(t *testing.T) {
	l := newFakeLink(nil)
	cmds := []command{{2, telinkOnOff(true)}, {3, telinkOnOff(false)}}
	if err := sendOn(l, cmds); err != nil {
		t.Fatal(err)
	}
	want := []command{cmds[0], cmds[0], cmds[0], cmds[1], cmds[1], cmds[1]}
	if !reflect.DeepEqual(l.sent, want) {
		t.Errorf("sent %v", l.sent)
	}
}

func TestSendOnDroppedLink(t *testing.T) {
	l := newFakeLink(nil)
	l.failSend = true
	err := sendOn(l, []command{{2, telinkOnOff(true)}})
	if !errors.Is(err, errLinkDropped) || l.alive() {
		t.Errorf("err %v alive %v", err, l.alive())
	}
}

func TestQueryOnIgnoresStaleReplies(t *testing.T) {
	l := newFakeLink(map[uint16]int{2: 300})
	l.replies <- fakeReply(2, 900) // left over from an earlier request
	got, err := queryOn(l, []uint16{2})
	if err != nil || got[2].Intensity != 300 {
		t.Errorf("%v %v", got, err)
	}
}

func TestQueryOnDroppedLink(t *testing.T) {
	l := newFakeLink(map[uint16]int{2: 300})
	l.dead = true
	if _, err := queryOn(l, []uint16{2}); !errors.Is(err, errLinkDropped) {
		t.Errorf("err %v", err)
	}
}

// A silent light is asked three times, and isn't an error here.
func TestQueryOnSilentLight(t *testing.T) {
	defer func(d time.Duration) { replyWait = d }(replyWait)
	replyWait = time.Millisecond
	l := newFakeLink(map[uint16]int{2: 300})
	got, err := queryOn(l, []uint16{2, 3})
	if err != nil || len(got) != 1 || got[2].Intensity != 300 || len(l.sent) != 4 {
		t.Errorf("%v %v sent %d", got, err, len(l.sent))
	}
}

func TestReserveSeq(t *testing.T) {
	var saved []uint32
	seq, err := reserveSeq(100, 2, func(n uint32) error { saved = append(saved, n); return nil })
	if err != nil {
		t.Fatal(err)
	}
	got := []uint32{seq(), seq(), seq()}
	if !reflect.DeepEqual(got, []uint32{100, 101, 102}) || !reflect.DeepEqual(saved, []uint32{102, 104}) {
		t.Errorf("got %v saved %v", got, saved)
	}
}

func TestReserveSeqExhausted(t *testing.T) {
	save := func(uint32) error { t.Error("saved"); return nil }
	if _, err := reserveSeq(0xFFFFFE, 2, save); err == nil {
		t.Error("exhausted sequence space should error")
	}
}

func TestReserveSeqSaveFailureWarns(t *testing.T) {
	defer func(w io.Writer) { warnOut = w }(warnOut)
	var warned bytes.Buffer
	warnOut = &warned
	saves := 0
	seq, err := reserveSeq(10, 2, func(uint32) error {
		if saves++; saves > 1 {
			return errors.New("disk full")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		seq()
	}
	if !strings.Contains(warned.String(), "disk full") {
		t.Errorf("warned %q", warned.String())
	}
}
