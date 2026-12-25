package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// meshReply is an access message a light sent back.
type meshReply struct {
	src    uint16
	access []byte
}

// link is a connection into the mesh.
type link interface {
	send(dst uint16, params []byte) error // one Telink command, sent once
	inbox() <-chan meshReply
	alive() bool
	close()
}

var errLinkDropped = errors.New("fixture dropped the Bluetooth connection")

// replyWait is how long one round of status requests waits for answers.
var replyWait = 1500 * time.Millisecond

const (
	sendRepeats = 3
	queryRounds = 3
)

// sendOn sends each command to its destination, repeated because nothing is
// acknowledged.
func sendOn(l link, cmds []command) error {
	for _, cmd := range cmds {
		for i := 0; i < sendRepeats; i++ {
			debugf("-> dst=%#04x params %x try %d/%d", cmd.dst, cmd.params, i+1, sendRepeats)
			if err := l.send(cmd.dst, cmd.params); err != nil {
				return err
			}
			time.Sleep(80 * time.Millisecond)
		}
	}
	time.Sleep(200 * time.Millisecond) // let queued writes go out
	return nil
}

// queryOn asks each light (unicast address) for its state. A light that
// doesn't answer is absent from the result, which also holds whatever was
// read before an error.
func queryOn(l link, addrs []uint16) (map[uint16]lightState, error) {
	states := map[uint16]lightState{}
	wanted := map[uint16]bool{}
	for _, a := range addrs {
		wanted[a] = true
	}
	drain(l) // a reply to an earlier request is not an answer to this one
	for round := 1; round <= queryRounds && answered(states) < len(wanted); round++ {
		for _, dst := range addrs {
			if s, ok := states[dst]; ok && !s.Unknown {
				continue
			}
			debugf("-> dst=%#04x status request %d/%d", dst, round, queryRounds)
			if err := l.send(dst, telinkStatusRequest()); err != nil {
				return states, err
			}
			time.Sleep(80 * time.Millisecond)
		}
		collectStatus(l, wanted, states, replyWait)
		if !l.alive() && answered(states) < len(wanted) {
			return states, errLinkDropped
		}
	}
	return states, nil
}

func drain(l link) {
	for {
		select {
		case <-l.inbox():
		default:
			return
		}
	}
}

// collectStatus reads replies into states until every wanted light has
// answered or the wait is over.
func collectStatus(l link, wanted map[uint16]bool, states map[uint16]lightState, wait time.Duration) {
	deadline := time.After(wait)
	for answered(states) < len(wanted) {
		select {
		case r := <-l.inbox():
			if wanted[r.src] && len(r.access) >= 11 && r.access[0] == opTelinkCmd {
				recordReply(states, r.src, r.access[1:11])
			}
		case <-deadline:
			return
		}
	}
}

// warnOut gets the warnings shown even without -v.
var warnOut io.Writer = os.Stderr

// reserveSeq hands out mesh sequence numbers starting at next. They are
// reserved (saved) *before* use, block at a time, so a crash can never cause a
// reused (replay-rejected) SEQ.
func reserveSeq(next, block uint32, save func(uint32) error) (func() uint32, error) {
	reserved := next
	reserve := func() error {
		if reserved+block >= 0xFFFFFF {
			return errors.New("mesh sequence space exhausted")
		}
		reserved += block
		return save(reserved)
	}
	if err := reserve(); err != nil {
		return nil, fmt.Errorf("persist sequence number: %w", err)
	}
	return func() uint32 {
		if next >= reserved {
			if err := reserve(); err != nil {
				fmt.Fprintf(warnOut, "amaranctl: warning: persist sequence number: %v\n", err)
			}
		}
		s := next
		next++
		return s
	}, nil
}
