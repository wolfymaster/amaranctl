package main

// A minimal, read-only SQLite 3 file reader: enough to walk table b-trees
// and decode records (including overflow pages). Used once, by `setup`, to
// pull the mesh keys and fixture list out of amaran Desktop's amaran.db
// without a cgo or third-party SQLite dependency.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

type sqliteDB struct {
	data     []byte
	pageSize int
	usable   int
}

type sqliteRow map[string]any

func openSQLite(data []byte) (*sqliteDB, error) {
	if len(data) < 100 || string(data[:16]) != "SQLite format 3\x00" {
		return nil, errors.New("not a SQLite 3 database")
	}
	ps := int(binary.BigEndian.Uint16(data[16:18]))
	if ps == 1 {
		ps = 65536
	}
	if enc := binary.BigEndian.Uint32(data[56:60]); enc != 0 && enc != 1 {
		return nil, fmt.Errorf("unsupported text encoding %d (want UTF-8)", enc)
	}
	return &sqliteDB{data: data, pageSize: ps, usable: ps - int(data[20])}, nil
}

func (db *sqliteDB) page(n uint32) ([]byte, error) {
	start := int(n-1) * db.pageSize
	if n == 0 || start+db.pageSize > len(db.data) {
		return nil, fmt.Errorf("page %d out of range", n)
	}
	return db.data[start : start+db.pageSize], nil
}

func readVarint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < 8 && i < len(b); i++ {
		v = v<<7 | uint64(b[i]&0x7F)
		if b[i]&0x80 == 0 {
			return v, i + 1
		}
	}
	if len(b) >= 9 {
		return v<<8 | uint64(b[8]), 9
	}
	return v, len(b)
}

// walkTable calls fn(rowid, payload) for every row in the table b-tree.
func (db *sqliteDB) walkTable(root uint32, fn func(int64, []byte) error) error {
	return db.walk(root, fn, 0)
}

func (db *sqliteDB) walk(pgno uint32, fn func(int64, []byte) error, depth int) error {
	if depth > 64 {
		return errors.New("b-tree too deep (corrupt file?)")
	}
	pg, err := db.page(pgno)
	if err != nil {
		return err
	}
	off := 0
	if pgno == 1 {
		off = 100
	}
	kind := pg[off]
	ncells := int(binary.BigEndian.Uint16(pg[off+3:]))
	switch kind {
	case 0x0D: // table leaf
		for i := 0; i < ncells; i++ {
			cp := int(binary.BigEndian.Uint16(pg[off+8+2*i:]))
			payloadLen, n1 := readVarint(pg[cp:])
			rowid, n2 := readVarint(pg[cp+n1:])
			payload, err := db.payload(pg, cp+n1+n2, int(payloadLen))
			if err != nil {
				return err
			}
			if err := fn(int64(rowid), payload); err != nil {
				return err
			}
		}
	case 0x05: // table interior
		for i := 0; i < ncells; i++ {
			cp := int(binary.BigEndian.Uint16(pg[off+12+2*i:]))
			if err := db.walk(binary.BigEndian.Uint32(pg[cp:]), fn, depth+1); err != nil {
				return err
			}
		}
		return db.walk(binary.BigEndian.Uint32(pg[off+8:]), fn, depth+1)
	default:
		return fmt.Errorf("page %d: unexpected b-tree page type %#x", pgno, kind)
	}
	return nil
}

// payload assembles a cell's record, following overflow pages if needed.
func (db *sqliteDB) payload(pg []byte, start, total int) ([]byte, error) {
	u := db.usable
	maxLocal := u - 35
	local := total
	if total > maxLocal {
		minLocal := (u-12)*32/255 - 23
		local = minLocal + (total-minLocal)%(u-4)
		if local > maxLocal {
			local = minLocal
		}
	}
	if start+local > len(pg) {
		return nil, errors.New("cell overruns page")
	}
	out := append([]byte{}, pg[start:start+local]...)
	if local == total {
		return out, nil
	}
	next := binary.BigEndian.Uint32(pg[start+local:])
	for len(out) < total {
		ov, err := db.page(next)
		if err != nil {
			return nil, err
		}
		n := min(u-4, total-len(out))
		out = append(out, ov[4:4+n]...)
		next = binary.BigEndian.Uint32(ov[:4])
	}
	return out, nil
}

// decodeRecord returns column values: nil, int64, float64, string or []byte.
func decodeRecord(rec []byte) ([]any, error) {
	hdrLen, n := readVarint(rec)
	if int(hdrLen) > len(rec) {
		return nil, errors.New("bad record header")
	}
	var types []uint64
	for p := n; p < int(hdrLen); {
		t, m := readVarint(rec[p:])
		types = append(types, t)
		p += m
	}
	body := rec[hdrLen:]
	vals := make([]any, len(types))
	for i, t := range types {
		var size int
		switch {
		case t == 0, t == 8, t == 9:
			size = 0
		case t >= 1 && t <= 4:
			size = int(t)
		case t == 5:
			size = 6
		case t == 6, t == 7:
			size = 8
		case t >= 12:
			size = int(t-12) / 2
		default:
			return nil, fmt.Errorf("reserved serial type %d", t)
		}
		if size > len(body) {
			return nil, errors.New("record body truncated")
		}
		b := body[:size]
		switch {
		case t == 0:
			vals[i] = nil
		case t == 8:
			vals[i] = int64(0)
		case t == 9:
			vals[i] = int64(1)
		case t <= 6:
			var v int64
			for _, x := range b {
				v = v<<8 | int64(x)
			}
			shift := 64 - 8*uint(size)
			vals[i] = v << shift >> shift // sign-extend
		case t == 7:
			vals[i] = math.Float64frombits(binary.BigEndian.Uint64(b))
		case t%2 == 0:
			vals[i] = append([]byte{}, b...)
		default:
			vals[i] = string(b)
		}
		body = body[size:]
	}
	return vals, nil
}

// readTable returns all rows of a named table as column-name maps.
func (db *sqliteDB) readTable(name string) ([]sqliteRow, error) {
	var root uint32
	var cols []string
	err := db.walkTable(1, func(_ int64, rec []byte) error {
		v, err := decodeRecord(rec)
		if err != nil || len(v) < 5 {
			return err
		}
		if v[0] == "table" && strings.EqualFold(fmt.Sprint(v[1]), name) {
			if r, ok := v[3].(int64); ok {
				root = uint32(r)
			}
			sql, _ := v[4].(string)
			cols = parseColumnNames(sql)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if root == 0 {
		return nil, fmt.Errorf("table %q not found", name)
	}
	var rows []sqliteRow
	err = db.walkTable(root, func(rowid int64, rec []byte) error {
		v, err := decodeRecord(rec)
		if err != nil {
			return err
		}
		row := sqliteRow{"rowid": rowid}
		for i, c := range cols {
			if i < len(v) {
				row[c] = v[i]
			} else {
				row[c] = nil // column added by ALTER TABLE after this row
			}
		}
		rows = append(rows, row)
		return nil
	})
	return rows, err
}

// parseColumnNames extracts column names from a CREATE TABLE statement.
func parseColumnNames(sql string) []string {
	open, close := strings.Index(sql, "("), strings.LastIndex(sql, ")")
	if open < 0 || close <= open {
		return nil
	}
	var defs []string
	depth, start := 0, open+1
	for i := open + 1; i < close; i++ {
		switch sql[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				defs = append(defs, sql[start:i])
				start = i + 1
			}
		}
	}
	defs = append(defs, sql[start:close])

	var cols []string
	for _, d := range defs {
		f := strings.Fields(strings.TrimSpace(d))
		if len(f) == 0 {
			continue
		}
		switch strings.ToUpper(f[0]) {
		case "PRIMARY", "UNIQUE", "FOREIGN", "CHECK", "CONSTRAINT":
			continue
		}
		cols = append(cols, strings.Trim(f[0], "\"`[]'"))
	}
	return cols
}
