package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type light struct {
	Key     string `json:"key"`
	Name    string `json:"name"`
	MAC     string `json:"mac"`
	Address uint16 `json:"address"`
}

type config struct {
	NetKey   string  `json:"netKey"`
	AppKey   string  `json:"appKey"`
	GroupAll uint16  `json:"groupAll"`
	Src      uint16  `json:"src"`
	Seq      uint32  `json:"seq"` // next mesh sequence number for Src
	Lights   []light `json:"lights"`
}

// Our own unicast address on the mesh. Deliberately not the app's
// provisioner address (0x0001) so our sequence numbers never collide with
// amaran Desktop's and trip the fixtures' replay protection.
const defaultSrc = 0x7F01

func configPath() (string, error) {
	if p := os.Getenv("AMARANCTL_CONFIG"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "amaranctl", "config.json"), nil
}

func loadConfig() (*config, string, error) {
	path, err := configPath()
	if err != nil {
		return nil, "", err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, path, fmt.Errorf("no config at %s, run `amaranctl setup` first", path)
	}
	if err != nil {
		return nil, path, err
	}
	var c config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, path, fmt.Errorf("parse %s: %w", path, err)
	}
	return &c, path, nil
}

func saveConfig(c *config, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c *config) keys() (*meshKeys, error) {
	nk, err1 := hex.DecodeString(c.NetKey)
	ak, err2 := hex.DecodeString(c.AppKey)
	if err1 != nil || err2 != nil {
		return nil, errors.New("config: netKey/appKey are not valid hex")
	}
	return newMeshKeys(nk, ak)
}

// findAmaranDB returns the most recently modified amaran.db under
// amaran Desktop's per-user data folder.
func findAmaranDB() (string, error) {
	base, err := os.UserConfigDir() // %APPDATA% on Windows
	if err != nil {
		return "", err
	}
	dirs := []string{filepath.Join(base, "amaran Desktop")}
	if home, err := os.UserHomeDir(); err == nil { // macOS layout, for completeness
		dirs = append(dirs, filepath.Join(home, "Library", "Application Support", "amaran Desktop"))
	}
	var hits []string
	for _, d := range dirs {
		m, _ := filepath.Glob(filepath.Join(d, "*", "amaran.db"))
		hits = append(hits, m...)
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("amaran.db not found under %s; pass --db <path>", dirs[0])
	}
	sort.Slice(hits, func(i, j int) bool {
		a, _ := os.Stat(hits[i])
		b, _ := os.Stat(hits[j])
		return a.ModTime().After(b.ModTime())
	})
	return hits[0], nil
}

var slugRe = regexp.MustCompile(`\s+`)

// slug turns "LS C300d II #1" into "ls-c300d-ii-1".
func slug(name string) string {
	s := strings.TrimSpace(name)
	s = regexp.MustCompile(`(?i)^amaran\s+`).ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "#", "")
	return slugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-")
}

func asInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		return int64(x), true
	}
	return 0, false
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	}
	return ""
}

// importFromDB reads mesh keys, fixtures and the All group out of amaran.db.
func importFromDB(dbPath string) (*config, error) {
	data, err := os.ReadFile(dbPath)
	if err != nil {
		return nil, err
	}
	db, err := openSQLite(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dbPath, err)
	}

	meshRows, err := db.readTable("mesh")
	if err != nil {
		return nil, err
	}
	c := &config{GroupAll: 0xC000, Src: defaultSrc}
	for _, r := range meshRows {
		if nk, ak := asString(r["net_key"]), asString(r["app_key"]); len(nk) == 32 && len(ak) == 32 {
			c.NetKey, c.AppKey = strings.ToUpper(nk), strings.ToUpper(ak)
			break
		}
	}
	if c.NetKey == "" {
		return nil, errors.New("no mesh network in amaran.db; pair the light in amaran Desktop first")
	}

	fixtures, err := db.readTable("fixtures")
	if err != nil {
		return nil, err
	}
	for _, r := range fixtures {
		state, _ := asInt(r["state"])
		addr, ok := asInt(r["node_address"])
		if state == 0 || !ok || addr <= 0 || addr > 0x7FFF {
			continue // deleted or unprovisioned
		}
		name := strings.TrimSpace(asString(r["name"]))
		c.Lights = append(c.Lights, light{
			Key: slug(name), Name: name,
			MAC:     strings.ToUpper(asString(r["mac_address"])),
			Address: uint16(addr),
		})
	}
	sort.Slice(c.Lights, func(i, j int) bool { return c.Lights[i].Address < c.Lights[j].Address })

	if groups, err := db.readTable("groups"); err == nil {
		for _, r := range groups {
			if strings.EqualFold(asString(r["name"]), "All") {
				if a, ok := asInt(r["node_address"]); ok && a >= 0xC000 && a <= 0xFEFF {
					c.GroupAll = uint16(a)
				}
			}
		}
	}

	// Start at a random high-ish point; persisted and strictly increasing after.
	c.Seq = 1_000_000 + rand.Uint32N(1_000_000)
	return c, nil
}

// resolveTargets maps a target string to mesh destination addresses.
// "" / "all" -> the All group; otherwise case-insensitive substring match on
// light key or name, sent to each light's unicast address.
func (c *config) resolveTargets(target string) ([]uint16, []string, error) {
	t := strings.ToLower(strings.TrimSpace(target))
	if t == "" || t == "all" || t == "*" {
		return []uint16{c.GroupAll}, []string{"all"}, nil
	}
	var addrs []uint16
	var names []string
	for _, l := range c.Lights {
		if strings.Contains(strings.ToLower(l.Key), t) || strings.Contains(strings.ToLower(l.Name), t) {
			addrs = append(addrs, l.Address)
			names = append(names, l.Name)
		}
	}
	if len(addrs) == 0 {
		return nil, nil, fmt.Errorf("no light matches %q (see `amaranctl lights`)", target)
	}
	return addrs, names, nil
}
