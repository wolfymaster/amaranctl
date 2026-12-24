package main

import (
	"bytes"
	"encoding/hex"
	"os"
	"testing"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 4493 §4 test vectors.
func TestAESCMAC(t *testing.T) {
	key := unhex(t, "2b7e151628aed2a6abf7158809cf4f3c")
	msg := unhex(t, "6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411e5fbc1191a0a52eff69f2445df4f9b17ad2b417be66c3710")
	for _, tc := range []struct {
		n    int
		want string
	}{
		{0, "bb1d6929e95937287fa37d129b756746"},
		{16, "070a16b46b4d4144f79bdd9dd04a287c"},
		{40, "dfa66747de9ae63030ca32611497c827"},
		{64, "51f0bebf7e3b9d92fc49741779363cfe"},
	} {
		if got := hex.EncodeToString(aesCMAC(key, msg[:tc.n])); got != tc.want {
			t.Errorf("len %d: got %s want %s", tc.n, got, tc.want)
		}
	}
}

// Mesh Profile 1.0 §8.1 sample data.
func TestKeyDerivationSpecVectors(t *testing.T) {
	nid, enc, priv := k2(unhex(t, "f7a2a44f8e8a8029064f173ddc1e2b00"))
	if nid != 0x7f || hex.EncodeToString(enc) != "9f589181a0f50de73c8070c7a6d27f46" ||
		hex.EncodeToString(priv) != "4c715bd4a64b938f99b453351653124f" {
		t.Errorf("k2 = %#x %x %x", nid, enc, priv)
	}
	if got := hex.EncodeToString(k3(unhex(t, "f7a2a44f8e8a8029064f173ddc1e2b00"))); got != "ff046958233db014" {
		t.Errorf("k3 = %s", got)
	}
	if got := k4(unhex(t, "3216d1509884b533248541792b877f98")); got != 0x38 {
		t.Errorf("k4 = %#x", got)
	}
}

// Vectors published by wesbos/amaran-BLE-control for a real amaran mesh.
func TestKeyDerivationAmaranVectors(t *testing.T) {
	k, err := newMeshKeys(unhex(t, "0D8094267D3F4EA5B06B324C8C0AD926"), unhex(t, "AB1C91DC421149FF87694B05A236F214"))
	if err != nil {
		t.Fatal(err)
	}
	if k.nid != 0x3B || k.aid != 0x03 ||
		hex.EncodeToString(k.encKey) != "ce1a0749c640a23be0bdf1c7c95fce93" ||
		hex.EncodeToString(k.privKey) != "96b5a15d3b3d3fa366251132ba16491c" {
		t.Errorf("got nid=%#x aid=%#x enc=%x priv=%x", k.nid, k.aid, k.encKey, k.privKey)
	}
}

// Byte-for-byte match against an independent Python reference built on the
// `cryptography` package's AES-CMAC / AES-CCM (testdata/ref.py).
func TestPDUsMatchReference(t *testing.T) {
	k, _ := newMeshKeys(unhex(t, "0D8094267D3F4EA5B06B324C8C0AD926"), unhex(t, "AB1C91DC421149FF87694B05A236F214"))
	cases := []struct {
		got  []byte
		want string
	}{
		{k.accessPDU(1234567, 0x7F01, 0xC000, 0x12345, opTelinkCmd, telinkOnOff(true)), "00bbe490927c41562b002ff4b595ef3b85fd3a798b34e7eac9ed258f8f9a"},
		{k.accessPDU(1000001, 0x0001, 10, 0, opTelinkCmd, telinkOnOff(false)), "003b2d43e763b8fc91d00f7c08d5e7e1c59838e45fd82f46fe9c2ee4772c"},
		{k.proxyConfigPDU(77, 0x7F01, 0, proxyCfgSetFilterType, []byte{0}), "023b7c129a0319908ad654b00b2448f56bab2dc9"},
		{k.proxyConfigPDU(78, 0x7F01, 0, proxyCfgAddAddresses, unhex(t, "7f01ffffc000")), "023b17c398f91426997076caaab16e744cb59234280b1c606b"},
	}
	for i, c := range cases {
		if got := hex.EncodeToString(c.got); got != c.want {
			t.Errorf("case %d:\n got %s\nwant %s", i, got, c.want)
		}
	}
	if got := hex.EncodeToString(k.networkID); got != "0df357c791f677c7" {
		t.Errorf("network id %s", got)
	}
}

func TestTelinkOnOff(t *testing.T) {
	if !bytes.Equal(telinkOnOff(true), []byte{0x8D, 0, 0, 0, 0, 0, 0, 0, 0x01, 0x8C}) ||
		!bytes.Equal(telinkOnOff(false), []byte{0x8C, 0, 0, 0, 0, 0, 0, 0, 0x00, 0x8C}) {
		t.Error("on/off payload mismatch")
	}
}

func TestProxySARRoundTrip(t *testing.T) {
	k, _ := newMeshKeys(make([]byte, 16), make([]byte, 16))
	pdu := k.accessPDU(5, 0x7F01, 10, 0, opTelinkCmd, telinkOnOff(true))
	if segs := segmentProxyPDU(pdu, 200); len(segs) != 1 || !bytes.Equal(segs[0], pdu) {
		t.Fatal("PDU that fits must not be segmented")
	}
	segs := segmentProxyPDU(pdu, 20)
	if len(segs) != 2 || segs[0][0] != 0x40 || segs[1][0] != 0xC0 {
		t.Fatalf("unexpected segmentation % x", segs)
	}
	var r sarReassembler
	var out []byte
	for _, s := range segs {
		if len(s) > 20 {
			t.Fatal("segment exceeds limit")
		}
		out = r.feed(s)
	}
	if !bytes.Equal(out, pdu) {
		t.Fatalf("reassembly mismatch")
	}
	if len(segmentProxyPDU(pdu, 10)) != 4 || segmentProxyPDU(pdu, 10)[1][0] != 0x80 {
		t.Fatal("expected first/continuation/.../last")
	}
}

func TestParseBeacon(t *testing.T) {
	b := make([]byte, 23)
	b[0], b[1] = proxyTypeBeacon, 0x01
	copy(b[3:11], []byte{1, 2, 3, 4, 5, 6, 7, 8})
	copy(b[11:15], []byte{0, 0, 0x12, 0x34})
	id, iv, ok := parseSecureBeacon(b)
	if !ok || iv != 0x1234 || !bytes.Equal(id, []byte{1, 2, 3, 4, 5, 6, 7, 8}) {
		t.Fatal("beacon parse failed")
	}
}

// testdata/amaran.db is a copy of a real amaran Desktop database with the
// mesh keys replaced by the public test vectors, device keys cleared and the
// MAC set to AA:BB:CC:DD:EE:FF.
func TestImportFromRealDB(t *testing.T) {
	if _, err := os.Stat("testdata/amaran.db"); err != nil {
		t.Skip("no testdata/amaran.db")
	}
	c, err := importFromDB("testdata/amaran.db")
	if err != nil {
		t.Fatal(err)
	}
	if c.NetKey != "0D8094267D3F4EA5B06B324C8C0AD926" || c.AppKey != "AB1C91DC421149FF87694B05A236F214" {
		t.Errorf("keys: %s %s", c.NetKey, c.AppKey)
	}
	if c.GroupAll != 0xC000 {
		t.Errorf("group %#x", c.GroupAll)
	}
	if len(c.Lights) != 1 || c.Lights[0].Name != "LS C300d II #1" || c.Lights[0].Address != 10 ||
		c.Lights[0].MAC != "AA:BB:CC:DD:EE:FF" || c.Lights[0].Key != "ls-c300d-ii-1" {
		t.Errorf("lights: %+v", c.Lights)
	}
	dsts, _, err := c.resolveTargets("c300d")
	if err != nil || len(dsts) != 1 || dsts[0] != 10 {
		t.Errorf("resolve: %v %v", dsts, err)
	}
}

func TestParseColumnNames(t *testing.T) {
	got := parseColumnNames(`CREATE TABLE "x" (uuid VARCHAR(36) NOT NULL, "name" TEXT, n NUMERIC(10, 2), PRIMARY KEY (uuid), UNIQUE (name))`)
	want := []string{"uuid", "name", "n"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v", got)
		}
	}
}

func TestTelinkStatusRequest(t *testing.T) {
	if got := hex.EncodeToString(telinkStatusRequest()); got != "0e00000000000000000e" {
		t.Errorf("got %s", got)
	}
}

// statusPayload packs fields the way decode_status in R44VC0RP/amcli reads them.
func statusPayload(low uint64, b8, b9 byte) []byte {
	p := make([]byte, 10)
	for i := 0; i < 8; i++ {
		p[i] = byte(low >> (8 * i))
	}
	p[8], p[9] = b8, b9
	p[0] = 0
	for _, b := range p[1:] {
		p[0] += b
	}
	return p
}

func TestDecodeStatus(t *testing.T) {
	const on = uint64(1) << 8
	cctLow := uint64(560)<<52 | uint64(10)<<45
	hsiLow := uint64(80&3)<<46 | uint64((120&7)<<5|80>>2)<<48 | uint64(120>>3)<<56
	cct := statusPayload(on|cctLow, 400>>2, 0x82)
	badSum := append([]byte{}, cct...)
	badSum[0]++

	for name, tc := range map[string]struct {
		p    []byte
		want string // "" means not a state
	}{
		"cct":   {cct, "on, 40%, 5600K"},
		"gm":    {statusPayload(on|uint64(560)<<52|uint64(13)<<45, 100, 0x82), "on, 40%, 5600K, gm+3"},
		"high":  {statusPayload(on|uint64(24)<<52|uint64(1)<<42|uint64(10)<<45, 100, 0x82), "on, 40%, 10240K"},
		"hsi":   {statusPayload(on|hsiLow, 500>>2, 0x81), "on, 50%, hue 120, sat 80"},
		"off":   {statusPayload(cctLow, 400>>2, 0x82), "off"},
		"sum":   {badSum, ""},
		"short": {cct[:9], ""},
		"other": {statusPayload(on, 0, 0x0A), ""},
	} {
		s, ok := decodeTelinkStatus(tc.p)
		got := ""
		if ok {
			got = s.String()
		}
		if got != tc.want {
			t.Errorf("%s: got %q want %q", name, got, tc.want)
		}
	}
}

func TestParseAccessPDU(t *testing.T) {
	netKey := unhex(t, "0D8094267D3F4EA5B06B324C8C0AD926")
	appKey := unhex(t, "AB1C91DC421149FF87694B05A236F214")
	k, _ := newMeshKeys(netKey, appKey)
	payload := telinkStatusRequest()
	const iv = 0x12345
	pdu := k.accessPDU(1234, 10, 0x0001, iv, opTelinkCmd, payload)

	check := func(name string, p []byte) {
		src, dst, access, ok := k.parseAccessPDU(p, iv)
		if !ok || src != 10 || dst != 0x0001 || !bytes.Equal(access, cat([]byte{opTelinkCmd}, payload)) {
			t.Errorf("%s: src=%d dst=%d access=%x ok=%v", name, src, dst, access, ok)
		}
	}
	check("whole", pdu)

	var r sarReassembler
	var joined []byte
	for _, seg := range segmentProxyPDU(pdu, 12) {
		joined = r.feed(seg)
	}
	check("reassembled", joined)

	bad := append([]byte{}, pdu...)
	bad[len(bad)-1] ^= 1
	if _, _, _, ok := k.parseAccessPDU(bad, iv); ok {
		t.Error("accepted a corrupt PDU")
	}
	netKey[0] ^= 1
	other, _ := newMeshKeys(netKey, appKey)
	if _, _, _, ok := other.parseAccessPDU(pdu, iv); ok {
		t.Error("accepted another mesh's PDU")
	}
	if _, _, _, ok := k.parseAccessPDU(pdu[:8], iv); ok {
		t.Error("accepted a truncated PDU")
	}
}
