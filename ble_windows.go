//go:build windows

package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"tinygo.org/x/bluetooth"
)

var (
	uuidProxyService = bluetooth.New16BitUUID(0x1828)
	uuidProxyDataIn  = bluetooth.New16BitUUID(0x2ADD)
	uuidProxyDataOut = bluetooth.New16BitUUID(0x2ADE)
)

const telinkCompanyID = 0x0211

// How long a Bluetooth call may take before it counts as failed. None of them
// has a timeout of its own, and any can hang.
const (
	connectWait  = 15 * time.Second
	discoverWait = 10 * time.Second
	callWait     = 5 * time.Second
)

type candidate struct {
	addr bluetooth.Address
	name string
	rssi int16
	ours bool // MAC matches a fixture from amaran.db
}

// advMAC pulls the fixture MAC Telink embeds in manufacturer data.
func advMAC(r bluetooth.ScanResult) string {
	for _, m := range r.ManufacturerData() {
		if m.CompanyID == telinkCompanyID && len(m.Data) >= 7 {
			var parts []string
			for _, b := range m.Data[1:7] {
				parts = append(parts, fmt.Sprintf("%02X", b))
			}
			return strings.Join(parts, ":")
		}
	}
	return ""
}

func scanProxies(ourMACs map[string]bool, timeout time.Duration) ([]candidate, error) {
	var mu sync.Mutex
	found := map[string]*candidate{}
	gotOurs := make(chan struct{}, 1)

	// An Adapter refuses to scan while an earlier scan hasn't ended, so each
	// gets its own, lest one that never stops blocks all that follow.
	adapter := new(bluetooth.Adapter)
	stop := func() {
		if err := bounded(callWait, adapter.StopScan); err != nil {
			debugf("stop scan: %v", err)
		}
	}
	// The grace after finding ours is for a stronger signal.
	cancel := stopScanAfter(gotOurs, timeout, 300*time.Millisecond, stop)
	defer cancel()

	onResult := func(_ *bluetooth.Adapter, r bluetooth.ScanResult) {
		addr := strings.ToUpper(r.Address.String())
		mac := advMAC(r)
		ours := ourMACs[addr] || (mac != "" && ourMACs[mac])
		if !ours && !r.HasServiceUUID(uuidProxyService) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		c, seen := found[addr]
		if !seen {
			c = &candidate{addr: r.Address}
			found[addr] = c
			debugf("found %s %q rssi=%d ours=%v", addr, r.LocalName(), r.RSSI, ours)
		}
		c.rssi = r.RSSI
		if n := r.LocalName(); n != "" {
			c.name = n
		}
		if ours && !c.ours {
			c.ours = true
			select {
			case gotOurs <- struct{}{}:
			default:
			}
		}
	}
	// found is only read if the scan has ended.
	if err := bounded(timeout+2*callWait, func() error { return adapter.Scan(onResult) }); err != nil {
		stop() // in case it is still going
		return nil, fmt.Errorf("bluetooth scan: %w", err)
	}

	var out []candidate
	for _, c := range found {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ours != out[j].ours {
			return out[i].ours
		}
		return out[i].rssi > out[j].rssi
	})
	return out, nil
}

// openProxy connects to a fixture and gets its proxy service ready to use. On
// failure the connection has been released.
//
// Calls that time out keep running, but the connection can still be released:
// what is left of them only touches objects that Disconnect doesn't free.
func openProxy(c candidate, k *meshKeys) (_ *proxyLink, err error) {
	// tinygo's WinRT backend releases the device itself when Windows reports a
	// drop, and then calls the connect handler. Each connection has its own
	// Adapter, as that is what the handler belongs to: a late event from an
	// earlier connection can't be taken for a drop of this one.
	conn := newConnState()
	adapter := new(bluetooth.Adapter)
	adapter.SetConnectHandler(func(_ bluetooth.Device, connected bool) {
		if !connected {
			conn.markDown()
			debugf("<- link status: disconnected")
		}
	})

	// A connection that completes after we've given up would keep the fixture
	// to itself (MaintainConnection is set), so it is disconnected.
	dev, err := withTimeoutLate(connectWait, func() (bluetooth.Device, error) {
		return adapter.Connect(c.addr, bluetooth.ConnectionParams{ConnectionTimeout: bluetooth.NewDuration(10 * time.Second)})
	}, func(late bluetooth.Device) {
		debugf("disconnecting a connection that arrived too late")
		conn.release(false, late.Disconnect)
	})
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	p := newProxyLink(conn, k, dev.Disconnect)
	opened := false
	defer func() { // also if something below panics
		if !opened {
			p.release(!errors.Is(err, errOtherMesh))
		}
	}()

	svc, err := discoverProxyService(dev, conn)
	if err != nil {
		return nil, err
	}
	if conn.isDown() {
		return nil, errLinkDropped
	}
	chars, err := withTimeout(discoverWait, func() ([]bluetooth.DeviceCharacteristic, error) {
		return svc.DiscoverCharacteristics([]bluetooth.UUID{uuidProxyDataIn, uuidProxyDataOut})
	})
	if err != nil {
		return nil, fmt.Errorf("discover characteristics: %w", err)
	}
	var dataIn, dataOut *bluetooth.DeviceCharacteristic
	for i := range chars {
		switch chars[i].UUID() {
		case uuidProxyDataIn:
			dataIn = &chars[i]
		case uuidProxyDataOut:
			dataOut = &chars[i]
		}
	}
	if dataIn == nil || dataOut == nil {
		return nil, errors.New("mesh proxy characteristics missing")
	}
	p.writeSeg = func(seg []byte) error {
		_, err := dataIn.WriteWithoutResponse(seg)
		return err
	}

	if conn.isDown() {
		return nil, errLinkDropped
	}
	if mtu, err := withTimeout(callWait, dataIn.GetMTU); err == nil && mtu > 23 {
		p.maxLen = int(mtu) - 3
	}
	debugf("ATT payload limit %d bytes", p.maxLen)

	if conn.isDown() {
		return nil, errLinkDropped
	}
	if err := bounded(discoverWait, func() error { return dataOut.EnableNotifications(p.onNotify) }); err != nil {
		return nil, fmt.Errorf("enable notifications: %w", err)
	}
	if err := p.awaitBeacon(2 * time.Second); err != nil {
		return nil, err
	}
	opened = true
	return p, nil
}

// discoverProxyService finds the Mesh Proxy service. WinRT creates the GATT
// session before the link is fully up, and an uncached service query issued
// too early can "succeed" with a partial list (seen on a second run right
// after a previous connection). So: let the link settle, then retry, and on
// failure report what Windows did return.
func discoverProxyService(dev bluetooth.Device, conn *connState) (bluetooth.DeviceService, error) {
	const attempts = 6
	var seen []string
	var lastErr error
	time.Sleep(400 * time.Millisecond)
	for i := 1; i <= attempts; i++ {
		if conn.isDown() {
			return bluetooth.DeviceService{}, errLinkDropped
		}
		all, err := withTimeout(discoverWait, func() ([]bluetooth.DeviceService, error) {
			return dev.DiscoverServices(nil)
		})
		if err == nil {
			seen = seen[:0]
			for _, s := range all {
				if s.UUID() == uuidProxyService {
					debugf("mesh proxy service found (attempt %d)", i)
					return s, nil
				}
				seen = append(seen, s.UUID().String())
			}
			lastErr = nil
		} else {
			lastErr = err
		}
		if conn.isDown() {
			return bluetooth.DeviceService{}, errLinkDropped
		}
		debugf("attempt %d/%d: proxy service not listed (got %v, err %v)", i, attempts, seen, err)
		time.Sleep(time.Duration(i) * 500 * time.Millisecond)
	}
	if lastErr != nil {
		return bluetooth.DeviceService{}, fmt.Errorf("service discovery failed: %w", lastErr)
	}
	return bluetooth.DeviceService{}, fmt.Errorf("fixture didn't expose the mesh proxy service (Windows listed %d services: %s)",
		len(seen), strings.Join(seen, ", "))
}

// withProxy reserves sequence numbers, connects through the nearest proxy
// fixture and runs fn, retrying on other connections until fn succeeds. fn may
// therefore run more than once. block is how many sequence numbers to reserve
// at a time.
func withProxy(c *config, saveSeq func(uint32) error, block uint32, scanTimeout time.Duration,
	fn func(p *proxyLink, seq func() uint32) error) error {
	k, err := c.keys()
	if err != nil {
		return err
	}

	seq, err := reserveSeq(c.Seq, block, saveSeq) // retries extend the block
	if err != nil {
		return err
	}

	if err := bluetooth.DefaultAdapter.Enable(); err != nil {
		return fmt.Errorf("enable bluetooth: %w", err)
	}

	ours := map[string]bool{}
	for _, l := range c.Lights {
		ours[strings.ToUpper(l.MAC)] = true
	}
	cands, err := scanProxies(ours, scanTimeout)
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		return errors.New("no mesh lights found nearby; is the light powered and Bluetooth on?")
	}

	var errs []string
	for _, cand := range cands {
		const conns = 3
		for try := 1; try <= conns; try++ {
			debugf("trying %s %q (connection %d/%d)", cand.addr.String(), cand.name, try, conns)
			p, err := openProxy(cand, k)
			if err == nil {
				err = fn(p, seq)
				p.release(err != nil)
				if err == nil {
					return nil
				}
			}
			debugf("  %v", err)
			errs = append(errs, fmt.Sprintf("%s (connection %d): %v", cand.addr.String(), try, err))
			if errors.Is(err, errOtherMesh) {
				break // not ours; no point retrying
			}
			time.Sleep(time.Duration(try) * time.Second) // let Windows tear the old link down
		}
	}
	return fmt.Errorf("could not reach the mesh:\n  %s", strings.Join(errs, "\n  "))
}

// sendCommands sends each command to its destination over one connection.
func sendCommands(c *config, saveSeq func(uint32) error, cmds []command, scanTimeout time.Duration) error {
	block := uint32(2 + sendRepeats*len(cmds))
	return withProxy(c, saveSeq, block, scanTimeout, func(p *proxyLink, seq func() uint32) error {
		if err := p.handshake(c.Src, c.GroupAll, seq); err != nil {
			return err
		}
		return sendOn(&bleLink{p}, cmds)
	})
}

// Fixtures address status replies here (the app's provisioner address),
// whoever asked, so the proxy filter has to let it through.
const provisionerAddr = 0x0001

// queryStatus asks each light (unicast address) for its state. A light that
// doesn't answer is absent from the result.
func queryStatus(c *config, saveSeq func(uint32) error, addrs []uint16, scanTimeout time.Duration) (map[uint16]lightState, error) {
	states := map[uint16]lightState{} // accumulates across connection retries
	block := uint32(2 + queryRounds*len(addrs))
	err := withProxy(c, saveSeq, block, scanTimeout, func(p *proxyLink, seq func() uint32) error {
		if err := p.handshake(c.Src, c.GroupAll, seq, provisionerAddr); err != nil {
			return err
		}
		var unread []uint16
		for _, a := range addrs {
			if s, ok := states[a]; !ok || s.Unknown {
				unread = append(unread, a)
			}
		}
		got, err := queryOn(&bleLink{p}, unread)
		for a, s := range got {
			states[a] = s
		}
		return err
	})
	return states, err
}

// newDialer sets up Bluetooth once and returns a dialFunc that connects
// through the nearest proxy fixture that works.
func newDialer(c *config, save func(uint32) error, scanTimeout time.Duration) (dialFunc, error) {
	k, err := c.keys()
	if err != nil {
		return nil, err
	}
	seq, err := reserveSeq(c.Seq, seqBlock, save)
	if err != nil {
		return nil, err
	}
	if err := bluetooth.DefaultAdapter.Enable(); err != nil {
		return nil, fmt.Errorf("enable bluetooth: %w", err)
	}
	ours := map[string]bool{}
	for _, l := range c.Lights {
		ours[strings.ToUpper(l.MAC)] = true
	}

	// Fixtures on another mesh stay on it, so they are tried only once.
	foreign := foreignProxies{}
	return func() (link, error) {
		cands, err := scanProxies(ours, scanTimeout)
		if err != nil {
			return nil, err
		}
		if len(cands) == 0 {
			return nil, errors.New("no mesh lights found nearby; is the light powered and Bluetooth on?")
		}
		var errs []string
		for _, cand := range cands {
			addr := cand.addr.String()
			if foreign[addr] {
				continue
			}
			debugf("trying %s %q", addr, cand.name)
			p, err := openProxy(cand, k)
			if err == nil {
				// Status replies go to provisionerAddr; see queryStatus.
				if err = p.handshake(c.Src, c.GroupAll, seq, provisionerAddr); err == nil {
					return &bleLink{p}, nil
				}
				p.release(true)
			}
			debugf("  %v", err)
			foreign.note(addr, cand.ours, err)
			errs = append(errs, fmt.Sprintf("%s: %v", addr, err))
		}
		if len(errs) == 0 {
			return nil, errors.New("found only lights on other mesh networks; is yours powered on?")
		}
		return nil, fmt.Errorf("could not reach the mesh: %s", strings.Join(errs, "; "))
	}, nil
}

func scanAndPrint(c *config, timeout time.Duration) error {
	if err := bluetooth.DefaultAdapter.Enable(); err != nil {
		return fmt.Errorf("enable bluetooth: %w", err)
	}
	ours := map[string]bool{}
	if c != nil {
		for _, l := range c.Lights {
			ours[strings.ToUpper(l.MAC)] = true
		}
	}
	cands, err := scanProxies(ours, timeout)
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		fmt.Println("no mesh proxy devices found")
		return nil
	}
	for _, c := range cands {
		tag := ""
		if c.ours {
			tag = "  (yours)"
		}
		fmt.Printf("%s  %4d dBm  %s%s\n", c.addr.String(), c.rssi, c.name, tag)
	}
	return nil
}
