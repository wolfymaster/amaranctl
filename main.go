// amaranctl switches and queries Sidus Mesh (Aputure / amaran) lights over
// Bluetooth, without the amaran Desktop app.
package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

var verbose bool

func debugf(format string, args ...any) {
	if verbose {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}

const usage = `amaranctl - switch Sidus Mesh (Aputure / amaran) lights over Bluetooth

Usage:
  amaranctl setup [--db PATH] [--src ADDR]   import mesh keys from amaran Desktop (once)
  amaranctl on  [TARGET]                     turn light(s) on
  amaranctl off [TARGET]                     turn light(s) off
  amaranctl toggle [TARGET]                  flip light(s); mixed on/off turns all off
  amaranctl status [TARGET]                  show what each light is doing
  amaranctl brightness N|+N|-N [TARGET]      set or step brightness, 0-100%
  amaranctl lights                           list lights imported by setup
  amaranctl scan                             list nearby mesh lights

TARGET defaults to "all" (the mesh's All group). Otherwise it is a
case-insensitive substring of a light's name or key, e.g. "c300d".

Global flags (before the command):
  -v           verbose Bluetooth / mesh logging on stderr
  -timeout D   how long to scan for a light (default 8s)
`

func main() {
	fs := flag.NewFlagSet("amaranctl", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	fs.BoolVar(&verbose, "v", false, "")
	timeout := fs.Duration("timeout", 8*time.Second, "")
	_ = fs.Parse(os.Args[1:])

	args := fs.Args()
	if len(args) == 0 {
		fs.Usage()
		os.Exit(2)
	}
	if err := run(args[0], args[1:], *timeout); err != nil {
		fmt.Fprintln(os.Stderr, "amaranctl:", err)
		os.Exit(1)
	}
}

func run(cmd string, args []string, timeout time.Duration) error {
	switch cmd {
	case "setup":
		return cmdSetup(args)
	case "on", "off":
		return cmdOnOff(cmd == "on", args, timeout)
	case "status", "toggle":
		return cmdQuery(cmd, args, timeout)
	case "brightness":
		return cmdBrightness(args, timeout)
	case "lights":
		c, path, err := loadConfig()
		if err != nil {
			return err
		}
		fmt.Printf("config: %s\nsource address: %#04x, All group: %#04x\n\n", path, c.Src, c.GroupAll)
		for _, l := range c.Lights {
			fmt.Printf("  %-20s  %-24s  addr %-5d  %s\n", l.Key, l.Name, l.Address, l.MAC)
		}
		return nil
	case "scan":
		c, _, _ := loadConfig() // optional: only used to flag your lights
		return scanAndPrint(c, timeout)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q (try `amaranctl help`)", cmd)
}

func parseAddr(s string) (uint16, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 0, 16)
	if err != nil || v == 0 || v > 0x7FFF {
		return 0, fmt.Errorf("--src must be a unicast address 0x0001-0x7FFF, got %q", s)
	}
	return uint16(v), nil
}

func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	dbPath := fs.String("db", "", "path to amaran.db (default: auto-detect)")
	src := fs.String("src", "", "mesh source address to send from (default 0x7F01)")
	_ = fs.Parse(args)

	path := *dbPath
	if path == "" {
		var err error
		if path, err = findAmaranDB(); err != nil {
			return err
		}
	}
	c, err := importFromDB(path)
	if err != nil {
		return err
	}
	if *src != "" {
		if c.Src, err = parseAddr(*src); err != nil {
			return err
		}
	}
	for _, l := range c.Lights {
		if l.Address == c.Src {
			return fmt.Errorf("source address %#04x collides with %s; pick another with --src", c.Src, l.Name)
		}
	}

	cfgPath, err := configPath()
	if err != nil {
		return err
	}
	// Re-running setup must never move the sequence number backwards.
	if old, _, err := loadConfig(); err == nil && old.Src == c.Src && old.Seq > c.Seq {
		c.Seq = old.Seq
	}
	if err := saveConfig(c, cfgPath); err != nil {
		return err
	}
	fmt.Printf("imported from %s\nwrote %s\n\n", path, cfgPath)
	if len(c.Lights) == 0 {
		fmt.Println("warning: no paired lights found in the database")
	}
	for _, l := range c.Lights {
		fmt.Printf("  %-20s  %s (mesh address %d)\n", l.Key, l.Name, l.Address)
	}
	return nil
}

func cmdQuery(cmd string, args []string, timeout time.Duration) error {
	c, path, err := loadConfig()
	if err != nil {
		return err
	}
	lights, err := c.targetLights(strings.Join(args, " "))
	if err != nil {
		return err
	}
	save := func(seq uint32) error { c.Seq = seq; return saveConfig(c, path) }
	query := func(addrs []uint16) (map[uint16]lightState, error) {
		return queryStatus(c, save, addrs, timeout)
	}
	if cmd == "status" {
		return status(os.Stdout, lights, query)
	}
	return toggle(os.Stdout, lights, query, func(dsts []uint16, on bool) error {
		return sendOnOff(c, save, dsts, on, timeout)
	})
}

func cmdOnOff(on bool, args []string, timeout time.Duration) error {
	c, path, err := loadConfig()
	if err != nil {
		return err
	}
	target := ""
	if len(args) > 0 {
		target = strings.Join(args, " ")
	}
	dsts, names, err := c.resolveTargets(target)
	if err != nil {
		return err
	}
	save := func(seq uint32) error { c.Seq = seq; return saveConfig(c, path) }
	if err := sendOnOff(c, save, dsts, on, timeout); err != nil {
		return err
	}
	state := "off"
	if on {
		state = "on"
	}
	fmt.Printf("%s: %s\n", strings.Join(names, ", "), state)
	return nil
}
