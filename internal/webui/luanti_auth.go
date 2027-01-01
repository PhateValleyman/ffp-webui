package webui

// Player authentication stores: auth.txt and auth.sqlite.
//
// The Go standard library has no SQLite driver and this backend must stay
// dependency-free, so auth.sqlite is handled by a small purpose-built
// reader/writer below. Reading supports rowid tables, overflow pages,
// UTF-8/UTF-16 text and WAL overlay (checksum-validated committed frames).
// Writing rebuilds the database file from the parsed schema and records,
// preserving all rowid tables, schema objects, indexes derived from their
// definitions, sqlite_sequence, page size, user_version and application_id.
// Writing is refused (without mutating the file) for WAL-mode databases,
// hot journals, WITHOUT ROWID or virtual tables, partial/expression
// indexes, auto-vacuum, reserved space, and generated columns in the auth
// tables. Those cases need the Python backend or a stopped server with a
// checkpointed database.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

type luantiAuthStore struct {
	available bool
	backend   string
	path      string
	note      string
}

func (s luantiAuthStore) toMap() map[string]any {
	return map[string]any{
		"available": s.available,
		"backend":   s.backend,
		"path":      s.path,
		"note":      s.note,
	}
}

func (m *luantiManager) authStoreLocked() (luantiAuthStore, error) {
	worldName := m.prefs.SelectedWorld
	if worldName == "" {
		return luantiAuthStore{note: "Select a world first."}, nil
	}
	world, err := m.itemPathLocked("worlds", worldName, true)
	if err != nil {
		return luantiAuthStore{}, err
	}
	settings := map[string]string{}
	if _, err := os.Stat(filepath.Join(world, "world.mt")); err == nil {
		text, err := luantiReadText(filepath.Join(world, "world.mt"), 1<<20)
		if err != nil {
			return luantiAuthStore{}, err
		}
		settings = luantiParseConf(text)
	}
	configured := strings.ToLower(settings["auth_backend"])
	sqlitePath := filepath.Join(world, "auth.sqlite")
	filesPath := filepath.Join(world, "auth.txt")
	var backend, path string
	switch configured {
	case "sqlite3", "sqlite":
		backend, path = "sqlite3", sqlitePath
	case "files", "file":
		backend, path = "files", filesPath
	case "":
		if luantiIsFile(sqlitePath) {
			backend, path = "sqlite3", sqlitePath
		} else if luantiIsFile(filesPath) {
			backend, path = "files", filesPath
		} else {
			return luantiAuthStore{note: "The world has no authentication database yet; start it once, then stop it before managing players."}, nil
		}
	default:
		return luantiAuthStore{backend: configured, note: "This authentication backend is not supported for offline management."}, nil
	}
	if luantiIsSymlink(path) {
		return luantiAuthStore{}, lValue("Luanti authentication database may not be a symlink")
	}
	if _, err := os.Stat(path); err == nil {
		fi, err := os.Lstat(path)
		if err != nil {
			return luantiAuthStore{}, luantiOSError(err)
		}
		if !fi.Mode().IsRegular() || fi.Size() > luantiMaxArchiveBytes {
			return luantiAuthStore{}, lValue("Authentication database is not a permitted regular file")
		}
	}
	available := luantiIsFile(path)
	note := ""
	if !available {
		note = "Authentication database will be created by Luanti when the world starts."
	}
	return luantiAuthStore{available: available, backend: backend, path: path, note: note}, nil
}

func luantiIsFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func luantiSplitLines(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func (m *luantiManager) playerList() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	store, err := m.authStoreLocked()
	if err != nil {
		return nil, err
	}
	result := store.toMap()
	if !store.available {
		result["players"] = []any{}
		return result, nil
	}
	if store.backend == "files" {
		data, err := os.ReadFile(store.path)
		if err != nil {
			return nil, luantiOSError(err)
		}
		players := []any{}
		for _, line := range luantiSplitLines(strings.ToValidUTF8(string(data), "�")) {
			row := strings.Split(line, ":")
			if len(row) == 0 || !luantiPlayerRe.MatchString(row[0]) {
				continue
			}
			privileges := []string{}
			if len(row) > 2 {
				for _, item := range strings.Split(row[2], ",") {
					if item != "" {
						privileges = append(privileges, item)
					}
				}
			}
			players = append(players, map[string]any{
				"name":         row[0],
				"password_set": len(row) > 1 && row[1] != "",
				"last_login":   nil,
				"privileges":   privileges,
				"online":       nil,
			})
		}
		sort.SliceStable(players, func(i, j int) bool {
			return strings.ToLower(players[i].(map[string]any)["name"].(string)) <
				strings.ToLower(players[j].(map[string]any)["name"].(string))
		})
		result["players"] = players
		return result, nil
	}
	players, err := sqlitePlayerList(store.path)
	if err != nil {
		return nil, err
	}
	result["players"] = players
	return result, nil
}

func luantiCheckPlayerName(nameValue any) (string, error) {
	name, ok := nameValue.(string)
	if !ok || !luantiPlayerRe.MatchString(name) {
		return "", lValue("Player name must be 1–20 ASCII letters, digits, underscore or hyphen")
	}
	return name, nil
}

func (m *luantiManager) playerAdd(nameValue any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before adding a player")
	}
	name, err := luantiCheckPlayerName(nameValue)
	if err != nil {
		return nil, err
	}
	store, err := m.authStoreLocked()
	if err != nil {
		return nil, err
	}
	if !store.available {
		note := store.note
		if note == "" {
			note = "Authentication database is unavailable"
		}
		return nil, lValue("%s", note)
	}
	if store.backend == "files" {
		data, err := os.ReadFile(store.path)
		if err != nil {
			return nil, luantiOSError(err)
		}
		lines := luantiSplitLines(strings.ToValidUTF8(string(data), "�"))
		for _, line := range lines {
			if strings.SplitN(line, ":", 2)[0] == name {
				return nil, lExists("Player already exists")
			}
		}
		if _, err := m.backupItemLocked("worlds", m.prefs.SelectedWorld); err != nil {
			return nil, err
		}
		lines = append(lines, name+"::")
		content := strings.TrimRight(strings.Join(lines, "\n"), " \t\r\n") + "\n"
		if err := m.writeWorldFileLocked(store.path, []byte(content)); err != nil {
			return nil, err
		}
	} else {
		db, err := sqliteOpen(store.path)
		if err != nil {
			return nil, err
		}
		if err := db.checkPlayerAdd(name); err != nil {
			return nil, err
		}
		if _, err := m.backupItemLocked("worlds", m.prefs.SelectedWorld); err != nil {
			return nil, err
		}
		if err := db.insertPlayer(name); err != nil {
			return nil, err
		}
		if err := db.writeRebuilt(store.path); err != nil {
			return nil, err
		}
		if err := m.setAuthOwnerLocked(store.path); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"name": name, "password_set": false,
		"note": "Created without a password. Set one with Luanti before exposing the server to players.",
	}, nil
}

func (m *luantiManager) playerDelete(nameValue any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before deleting a player")
	}
	name, err := luantiCheckPlayerName(nameValue)
	if err != nil {
		return nil, err
	}
	store, err := m.authStoreLocked()
	if err != nil {
		return nil, err
	}
	if !store.available {
		note := store.note
		if note == "" {
			note = "Authentication database is unavailable"
		}
		return nil, lValue("%s", note)
	}
	if _, err := m.backupItemLocked("worlds", m.prefs.SelectedWorld); err != nil {
		return nil, err
	}
	if store.backend == "files" {
		data, err := os.ReadFile(store.path)
		if err != nil {
			return nil, luantiOSError(err)
		}
		lines := luantiSplitLines(strings.ToValidUTF8(string(data), "�"))
		var kept []string
		for _, line := range lines {
			if strings.SplitN(line, ":", 2)[0] != name {
				kept = append(kept, line)
			}
		}
		if len(kept) == len(lines) {
			return nil, lNotFound("Player record was not found")
		}
		content := strings.TrimRight(strings.Join(kept, "\n"), " \t\r\n")
		if len(kept) > 0 {
			content += "\n"
		}
		if err := m.writeWorldFileLocked(store.path, []byte(content)); err != nil {
			return nil, err
		}
	} else {
		db, err := sqliteOpen(store.path)
		if err != nil {
			return nil, err
		}
		if err := db.deletePlayer(name); err != nil {
			return nil, err
		}
		if err := db.writeRebuilt(store.path); err != nil {
			return nil, err
		}
		if err := m.setAuthOwnerLocked(store.path); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"name": name, "deleted": true,
		"note": "Authentication and privilege records were removed. Player inventory/position data remains in the world for recovery.",
	}, nil
}

// --- Minimal SQLite file reader ---

type sqliteValue = any // nil, int64, float64, string or []byte

type sqliteRecord struct {
	rowID  int64
	values []sqliteValue
}

type sqliteColumn struct {
	name       string
	declType   string
	rest       string
	primaryKey bool
	pkDesc     bool
	unique     bool
	generated  bool
	collate    string
	hasDefault bool
	defaultRaw string
}

type sqliteConstraint struct {
	columns []sqliteIndexColumn
	primary bool
}

type sqliteTable struct {
	name         string
	sql          string
	rootPage     int
	columns      []sqliteColumn
	constraints  []sqliteConstraint // table-level PRIMARY KEY / UNIQUE, in order
	records      []sqliteRecord
	withoutRowID bool
	virtual      bool
	autoIncr     bool
	rowIDAlias   int // column index or -1
}

func (t *sqliteTable) columnIndex(name string) int {
	for i, column := range t.columns {
		if strings.EqualFold(column.name, name) {
			return i
		}
	}
	return -1
}

func (t *sqliteTable) value(record sqliteRecord, column int) sqliteValue {
	if column == t.rowIDAlias {
		return record.rowID
	}
	if column < 0 {
		return nil
	}
	if column >= len(record.values) {
		// Records written before a column was added read as its default.
		if column < len(t.columns) && t.columns[column].hasDefault {
			if value, err := sqliteDefaultValue(t.columns[column]); err == nil {
				return value
			}
		}
		return nil
	}
	return record.values[column]
}

type sqliteSchemaEntry struct {
	typ      string
	name     string
	tblName  string
	rootPage int
	sql      string
	sqlNull  bool
}

type sqliteDB struct {
	pageSize      int
	reserved      int
	encoding      int
	writeVersion  int
	readVersion   int
	changeCounter uint32
	schemaCookie  uint32
	schemaFormat  uint32
	cacheSize     uint32
	autoVacuum    uint32
	userVersion   uint32
	appID         uint32
	versionValid  uint32
	sqliteVersion uint32
	pages         map[int][]byte
	pageCount     int
	walPresent    bool
	schema        []sqliteSchemaEntry
	tables        map[string]*sqliteTable
	tableOrder    []*sqliteTable
}

func sqliteCorrupt(format string, args ...any) error {
	return lValue("Cannot read Luanti auth database: "+format, args...)
}

func sqliteOpen(path string) (*sqliteDB, error) {
	if fi, err := os.Stat(path + "-journal"); err == nil && fi.Size() > 0 {
		return nil, lRuntime("Luanti auth database has a hot journal; start and stop Luanti once to recover it before offline player management")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, luantiOSError(err)
	}
	if len(data) < 100 || string(data[:16]) != "SQLite format 3\x00" {
		return nil, sqliteCorrupt("file is not a database")
	}
	db := &sqliteDB{pages: map[int][]byte{}, tables: map[string]*sqliteTable{}}
	db.pageSize = int(binary.BigEndian.Uint16(data[16:18]))
	if db.pageSize == 1 {
		db.pageSize = 65536
	}
	if db.pageSize < 512 || db.pageSize > 65536 || db.pageSize&(db.pageSize-1) != 0 {
		return nil, sqliteCorrupt("unsupported page size")
	}
	db.writeVersion = int(data[18])
	db.readVersion = int(data[19])
	db.reserved = int(data[20])
	db.changeCounter = binary.BigEndian.Uint32(data[24:28])
	db.schemaCookie = binary.BigEndian.Uint32(data[40:44])
	db.schemaFormat = binary.BigEndian.Uint32(data[44:48])
	db.cacheSize = binary.BigEndian.Uint32(data[48:52])
	db.autoVacuum = binary.BigEndian.Uint32(data[52:56])
	db.encoding = int(binary.BigEndian.Uint32(data[56:60]))
	if db.encoding < 1 || db.encoding > 3 {
		db.encoding = 1
	}
	db.userVersion = binary.BigEndian.Uint32(data[60:64])
	db.appID = binary.BigEndian.Uint32(data[68:72])
	db.versionValid = binary.BigEndian.Uint32(data[92:96])
	db.sqliteVersion = binary.BigEndian.Uint32(data[96:100])
	mainPages := len(data) / db.pageSize
	for page := 1; page <= mainPages; page++ {
		db.pages[page] = data[(page-1)*db.pageSize : page*db.pageSize]
	}
	db.pageCount = mainPages
	if headerPages := int(binary.BigEndian.Uint32(data[28:32])); headerPages > db.pageCount && db.writeVersion != 2 {
		// A truncated main file outside WAL mode is corrupt; missing pages
		// will fail when read. Keep the header count for error reporting.
		db.pageCount = headerPages
	}
	if wal, err := os.ReadFile(path + "-wal"); err == nil && len(wal) > 0 {
		db.walPresent = true
		if err := db.applyWAL(wal); err != nil {
			return nil, err
		}
	}
	if err := db.readSchema(); err != nil {
		return nil, err
	}
	return db, nil
}

func sqliteWALChecksum(data []byte, s1, s2 uint32, bigEndian bool) (uint32, uint32) {
	for i := 0; i+8 <= len(data); i += 8 {
		var x, y uint32
		if bigEndian {
			x = binary.BigEndian.Uint32(data[i:])
			y = binary.BigEndian.Uint32(data[i+4:])
		} else {
			x = binary.LittleEndian.Uint32(data[i:])
			y = binary.LittleEndian.Uint32(data[i+4:])
		}
		s1 += x + s2
		s2 += y + s1
	}
	return s1, s2
}

func (db *sqliteDB) applyWAL(wal []byte) error {
	if len(wal) < 32 {
		return sqliteCorrupt("truncated WAL file")
	}
	magic := binary.BigEndian.Uint32(wal[0:4])
	if magic != 0x377f0682 && magic != 0x377f0683 {
		return sqliteCorrupt("invalid WAL header")
	}
	bigEndian := magic == 0x377f0683
	walPageSize := int(binary.BigEndian.Uint32(wal[8:12]))
	if walPageSize != db.pageSize {
		return sqliteCorrupt("WAL page size does not match database")
	}
	salt1 := binary.BigEndian.Uint32(wal[16:20])
	salt2 := binary.BigEndian.Uint32(wal[20:24])
	s1, s2 := sqliteWALChecksum(wal[:24], 0, 0, bigEndian)
	if s1 != binary.BigEndian.Uint32(wal[24:28]) || s2 != binary.BigEndian.Uint32(wal[28:32]) {
		return sqliteCorrupt("WAL header checksum mismatch")
	}
	pending := map[int][]byte{}
	offset := 32
	for offset+24+db.pageSize <= len(wal) {
		frame := wal[offset:]
		pageNumber := int(binary.BigEndian.Uint32(frame[0:4]))
		commitSize := int(binary.BigEndian.Uint32(frame[4:8]))
		if binary.BigEndian.Uint32(frame[8:12]) != salt1 || binary.BigEndian.Uint32(frame[12:16]) != salt2 {
			break
		}
		s1, s2 = sqliteWALChecksum(frame[:8], s1, s2, bigEndian)
		s1, s2 = sqliteWALChecksum(frame[24:24+db.pageSize], s1, s2, bigEndian)
		if s1 != binary.BigEndian.Uint32(frame[16:20]) || s2 != binary.BigEndian.Uint32(frame[20:24]) {
			break
		}
		if pageNumber < 1 {
			break
		}
		page := make([]byte, db.pageSize)
		copy(page, frame[24:24+db.pageSize])
		pending[pageNumber] = page
		if commitSize > 0 {
			for number, content := range pending {
				db.pages[number] = content
			}
			pending = map[int][]byte{}
			db.pageCount = commitSize
		}
		offset += 24 + db.pageSize
	}
	return nil
}

func (db *sqliteDB) page(number int) ([]byte, error) {
	page, ok := db.pages[number]
	if !ok || number < 1 || number > db.pageCount {
		return nil, sqliteCorrupt("missing database page %d", number)
	}
	return page, nil
}

func sqliteVarint(data []byte, offset int) (int64, int, error) {
	var value int64
	for i := 0; i < 9; i++ {
		if offset+i >= len(data) {
			return 0, 0, sqliteCorrupt("truncated varint")
		}
		b := data[offset+i]
		if i == 8 {
			value = value<<8 | int64(b)
			return value, 9, nil
		}
		value = value<<7 | int64(b&0x7f)
		if b&0x80 == 0 {
			return value, i + 1, nil
		}
	}
	return 0, 0, sqliteCorrupt("invalid varint")
}

func (db *sqliteDB) usableSize() int { return db.pageSize - db.reserved }

// localPayload returns how many payload bytes are stored on the btree page
// itself for table-leaf and index cells.
func (db *sqliteDB) localPayload(payload int, tableLeaf bool) int {
	usable := db.usableSize()
	var threshold int
	if tableLeaf {
		threshold = usable - 35
	} else {
		threshold = ((usable - 12) * 64 / 255) - 23
	}
	if payload <= threshold {
		return payload
	}
	minLocal := ((usable - 12) * 32 / 255) - 23
	local := minLocal + (payload-minLocal)%(usable-4)
	if local <= threshold {
		return local
	}
	return minLocal
}

func (db *sqliteDB) readPayload(page []byte, offset int, payloadLen int, tableLeaf bool) ([]byte, error) {
	local := db.localPayload(payloadLen, tableLeaf)
	if offset+local > len(page) {
		return nil, sqliteCorrupt("cell payload exceeds page")
	}
	payload := append([]byte(nil), page[offset:offset+local]...)
	if local == payloadLen {
		return payload, nil
	}
	if offset+local+4 > len(page) {
		return nil, sqliteCorrupt("missing overflow pointer")
	}
	overflowPage := int(binary.BigEndian.Uint32(page[offset+local:]))
	seen := map[int]bool{}
	for len(payload) < payloadLen {
		if overflowPage == 0 || seen[overflowPage] {
			return nil, sqliteCorrupt("broken overflow chain")
		}
		seen[overflowPage] = true
		page, err := db.page(overflowPage)
		if err != nil {
			return nil, err
		}
		next := int(binary.BigEndian.Uint32(page[0:4]))
		chunk := db.usableSize() - 4
		if remaining := payloadLen - len(payload); remaining < chunk {
			chunk = remaining
		}
		if 4+chunk > len(page) {
			return nil, sqliteCorrupt("overflow page too small")
		}
		payload = append(payload, page[4:4+chunk]...)
		overflowPage = next
	}
	return payload, nil
}

func (db *sqliteDB) decodeText(data []byte) string {
	switch db.encoding {
	case 2, 3:
		units := make([]uint16, 0, len(data)/2)
		for i := 0; i+2 <= len(data); i += 2 {
			if db.encoding == 2 {
				units = append(units, binary.LittleEndian.Uint16(data[i:]))
			} else {
				units = append(units, binary.BigEndian.Uint16(data[i:]))
			}
		}
		return string(utf16.Decode(units))
	default:
		return string(data)
	}
}

func (db *sqliteDB) decodeRecord(payload []byte) ([]sqliteValue, error) {
	headerLen, used, err := sqliteVarint(payload, 0)
	if err != nil || headerLen < int64(used) || headerLen > int64(len(payload)) {
		return nil, sqliteCorrupt("invalid record header")
	}
	var serialTypes []int64
	offset := used
	for offset < int(headerLen) {
		serial, n, err := sqliteVarint(payload, offset)
		if err != nil {
			return nil, err
		}
		serialTypes = append(serialTypes, serial)
		offset += n
	}
	values := make([]sqliteValue, 0, len(serialTypes))
	offset = int(headerLen)
	for _, serial := range serialTypes {
		switch {
		case serial == 0:
			values = append(values, nil)
		case serial >= 1 && serial <= 6:
			sizes := []int{0, 1, 2, 3, 4, 6, 8}
			size := sizes[serial]
			if offset+size > len(payload) {
				return nil, sqliteCorrupt("truncated integer value")
			}
			var value int64
			for i := 0; i < size; i++ {
				value = value<<8 | int64(payload[offset+i])
			}
			if size > 0 && payload[offset]&0x80 != 0 {
				value -= 1 << uint(size*8)
			}
			values = append(values, value)
			offset += size
		case serial == 7:
			if offset+8 > len(payload) {
				return nil, sqliteCorrupt("truncated float value")
			}
			values = append(values, math.Float64frombits(binary.BigEndian.Uint64(payload[offset:])))
			offset += 8
		case serial == 8:
			values = append(values, int64(0))
		case serial == 9:
			values = append(values, int64(1))
		case serial >= 12 && serial%2 == 0:
			size := int((serial - 12) / 2)
			if offset+size > len(payload) {
				return nil, sqliteCorrupt("truncated blob value")
			}
			values = append(values, append([]byte(nil), payload[offset:offset+size]...))
			offset += size
		case serial >= 13:
			size := int((serial - 13) / 2)
			if offset+size > len(payload) {
				return nil, sqliteCorrupt("truncated text value")
			}
			values = append(values, db.decodeText(payload[offset:offset+size]))
			offset += size
		default:
			return nil, sqliteCorrupt("reserved serial type %d", serial)
		}
	}
	return values, nil
}

// scanTable reads every record of a rowid table btree in rowid order.
func (db *sqliteDB) scanTable(rootPage int) ([]sqliteRecord, error) {
	var records []sqliteRecord
	visited := map[int]bool{}
	var walk func(pageNumber int, depth int) error
	walk = func(pageNumber int, depth int) error {
		if depth > 100 || visited[pageNumber] {
			return sqliteCorrupt("table btree is cyclic or too deep")
		}
		visited[pageNumber] = true
		page, err := db.page(pageNumber)
		if err != nil {
			return err
		}
		offset := 0
		if pageNumber == 1 {
			offset = 100
		}
		if offset+8 > len(page) {
			return sqliteCorrupt("truncated btree page")
		}
		pageType := page[offset]
		cellCount := int(binary.BigEndian.Uint16(page[offset+3:]))
		headerSize := 8
		if pageType == 0x02 || pageType == 0x05 {
			headerSize = 12
		}
		pointerBase := offset + headerSize
		if pointerBase+2*cellCount > len(page) {
			return sqliteCorrupt("cell pointer array exceeds page")
		}
		cellOffset := func(index int) int {
			return int(binary.BigEndian.Uint16(page[pointerBase+2*index:]))
		}
		switch pageType {
		case 0x05: // interior table
			for i := 0; i < cellCount; i++ {
				cell := cellOffset(i)
				if cell+4 > len(page) {
					return sqliteCorrupt("interior cell exceeds page")
				}
				child := int(binary.BigEndian.Uint32(page[cell:]))
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
			rightmost := int(binary.BigEndian.Uint32(page[offset+8:]))
			return walk(rightmost, depth+1)
		case 0x0d: // leaf table
			for i := 0; i < cellCount; i++ {
				cell := cellOffset(i)
				payloadLen, used, err := sqliteVarint(page, cell)
				if err != nil {
					return err
				}
				rowID, used2, err := sqliteVarint(page, cell+used)
				if err != nil {
					return err
				}
				if payloadLen < 0 || payloadLen > luantiMaxArchiveBytes {
					return sqliteCorrupt("record payload too large")
				}
				payload, err := db.readPayload(page, cell+used+used2, int(payloadLen), true)
				if err != nil {
					return err
				}
				values, err := db.decodeRecord(payload)
				if err != nil {
					return err
				}
				records = append(records, sqliteRecord{rowID: rowID, values: values})
			}
			return nil
		default:
			return sqliteCorrupt("unexpected btree page type 0x%02x", pageType)
		}
	}
	if err := walk(rootPage, 0); err != nil {
		return nil, err
	}
	sort.Slice(records, func(i, j int) bool { return records[i].rowID < records[j].rowID })
	return records, nil
}

func (db *sqliteDB) readSchema() error {
	records, err := db.scanTable(1)
	if err != nil {
		return err
	}
	for _, record := range records {
		if len(record.values) < 5 {
			continue
		}
		entry := sqliteSchemaEntry{}
		entry.typ, _ = record.values[0].(string)
		entry.name, _ = record.values[1].(string)
		entry.tblName, _ = record.values[2].(string)
		if root, ok := record.values[3].(int64); ok {
			entry.rootPage = int(root)
		}
		if sql, ok := record.values[4].(string); ok {
			entry.sql = sql
		} else {
			entry.sqlNull = true
		}
		db.schema = append(db.schema, entry)
	}
	for _, entry := range db.schema {
		if entry.typ != "table" {
			continue
		}
		table := &sqliteTable{name: entry.name, sql: entry.sql, rootPage: entry.rootPage, rowIDAlias: -1}
		parseCreateTable(table)
		db.tables[strings.ToLower(entry.name)] = table
		db.tableOrder = append(db.tableOrder, table)
		if table.virtual || table.withoutRowID {
			continue
		}
		if entry.rootPage <= 0 {
			continue
		}
		table.records, err = db.scanTable(entry.rootPage)
		if err != nil {
			return err
		}
	}
	return nil
}

// --- CREATE TABLE / CREATE INDEX parsing (definitions only) ---

func sqliteStripQuoted(sql string) string {
	var out strings.Builder
	for i := 0; i < len(sql); i++ {
		switch sql[i] {
		case '\'':
			i++
			for i < len(sql) {
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			out.WriteString("''")
		default:
			out.WriteByte(sql[i])
		}
	}
	return out.String()
}

// sqliteParenGroup returns the content of the first parenthesised group and
// the text after it, respecting quoted strings and identifiers.
func sqliteParenGroup(sql string) (string, string, bool) {
	start := strings.Index(sql, "(")
	if start < 0 {
		return "", "", false
	}
	depth := 0
	for i := start; i < len(sql); i++ {
		switch sql[i] {
		case '\'':
			i++
			for i < len(sql) && sql[i] != '\'' {
				i++
			}
		case '"', '`':
			quote := sql[i]
			i++
			for i < len(sql) && sql[i] != quote {
				i++
			}
		case '[':
			for i < len(sql) && sql[i] != ']' {
				i++
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return sql[start+1 : i], sql[i+1:], true
			}
		}
	}
	return "", "", false
}

func sqliteSplitTopLevel(text string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\'':
			i++
			for i < len(text) && text[i] != '\'' {
				if text[i] == '\'' && i+1 < len(text) && text[i+1] == '\'' {
					i++
				}
				i++
			}
		case '"', '`':
			quote := text[i]
			i++
			for i < len(text) && text[i] != quote {
				i++
			}
		case '[':
			for i < len(text) && text[i] != ']' {
				i++
			}
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, text[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, text[start:])
	return parts
}

// sqliteIdentifier reads one identifier at the start of text, returning the
// unquoted name and the remaining text.
func sqliteIdentifier(text string) (string, string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", ""
	}
	switch text[0] {
	case '"', '`':
		quote := text[0]
		var name strings.Builder
		for i := 1; i < len(text); i++ {
			if text[i] == quote {
				if i+1 < len(text) && text[i+1] == quote {
					name.WriteByte(quote)
					i++
					continue
				}
				return name.String(), text[i+1:]
			}
			name.WriteByte(text[i])
		}
		return name.String(), ""
	case '[':
		if end := strings.Index(text, "]"); end >= 0 {
			return text[1:end], text[end+1:]
		}
		return text[1:], ""
	default:
		end := 0
		for end < len(text) {
			c := text[end]
			if c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80 {
				end++
			} else {
				break
			}
		}
		return text[:end], text[end:]
	}
}

var (
	sqliteWordRe    = func(word string) *regexp.Regexp { return regexp.MustCompile(`(?i)\b` + word + `\b`) }
	sqlitePKRe      = regexp.MustCompile(`(?i)\bPRIMARY\s+KEY\b(\s+DESC)?`)
	sqliteCollateRe = regexp.MustCompile(`(?i)\bCOLLATE\s+([A-Za-z0-9_]+)`)
	sqliteDefaultRe = regexp.MustCompile(`(?is)\bDEFAULT\s+(\((?:[^()]|\([^()]*\))*\)|'(?:[^']|'')*'|"(?:[^"]|"")*"|[^\s,]+)`)
)

type sqliteIndexColumn struct {
	name    string
	desc    bool
	collate string
}

func sqliteParseIndexColumns(text string) ([]sqliteIndexColumn, bool) {
	var columns []sqliteIndexColumn
	for _, part := range sqliteSplitTopLevel(text) {
		name, rest := sqliteIdentifier(part)
		if name == "" {
			return nil, false
		}
		column := sqliteIndexColumn{name: name, collate: "BINARY"}
		restUpper := strings.ToUpper(sqliteStripQuoted(rest))
		if match := sqliteCollateRe.FindStringSubmatch(rest); match != nil {
			column.collate = strings.ToUpper(match[1])
			restUpper = sqliteCollateRe.ReplaceAllString(restUpper, "")
		}
		for _, token := range strings.Fields(restUpper) {
			switch token {
			case "ASC":
			case "DESC":
				column.desc = true
			default:
				return nil, false // expression index
			}
		}
		columns = append(columns, column)
	}
	return columns, len(columns) > 0
}

func parseCreateTable(table *sqliteTable) {
	sql := table.sql
	upper := strings.ToUpper(sqliteStripQuoted(sql))
	if strings.Contains(upper, "CREATE VIRTUAL TABLE") {
		table.virtual = true
		return
	}
	if strings.Contains(upper, "WITHOUT ROWID") {
		table.withoutRowID = true
	}
	body, _, ok := sqliteParenGroup(sql)
	if !ok {
		return
	}
	for _, part := range sqliteSplitTopLevel(body) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		first, rest := sqliteIdentifier(part)
		keyword := strings.ToUpper(first)
		if keyword == "CONSTRAINT" {
			_, rest = sqliteIdentifier(rest)
			first, rest = sqliteIdentifier(rest)
			keyword = strings.ToUpper(first)
		}
		switch keyword {
		case "PRIMARY", "UNIQUE":
			group, _, found := sqliteParenGroup(part)
			if !found {
				continue
			}
			columns, valid := sqliteParseIndexColumns(group)
			if valid {
				table.constraints = append(table.constraints, sqliteConstraint{columns: columns, primary: keyword == "PRIMARY"})
			}
		case "CHECK", "FOREIGN":
			continue
		default:
			column := sqliteColumn{name: first, rest: rest, collate: "BINARY"}
			stripped := sqliteStripQuoted(rest)
			// Declared type: tokens before the first constraint keyword.
			decl := stripped
			for _, marker := range []string{"PRIMARY", "UNIQUE", "NOT", "CHECK", "DEFAULT", "COLLATE", "REFERENCES", "GENERATED", "AS"} {
				if index := sqliteWordRe(marker).FindStringIndex(decl); index != nil {
					decl = decl[:index[0]]
				}
			}
			column.declType = strings.TrimSpace(decl)
			if match := sqlitePKRe.FindStringSubmatch(stripped); match != nil {
				column.primaryKey = true
				column.pkDesc = strings.TrimSpace(match[1]) != ""
			}
			column.unique = sqliteWordRe("UNIQUE").MatchString(stripped)
			column.generated = sqliteWordRe("GENERATED").MatchString(stripped) ||
				regexp.MustCompile(`(?i)\bAS\s*\(`).MatchString(stripped)
			if match := sqliteCollateRe.FindStringSubmatch(rest); match != nil {
				column.collate = strings.ToUpper(match[1])
			}
			if match := sqliteDefaultRe.FindStringSubmatch(rest); match != nil {
				column.hasDefault = true
				column.defaultRaw = strings.TrimSpace(match[1])
			}
			if sqliteWordRe("AUTOINCREMENT").MatchString(stripped) {
				table.autoIncr = true
			}
			table.columns = append(table.columns, column)
		}
	}
	// Rowid alias: a single INTEGER PRIMARY KEY column (not DESC at column
	// level). Table-level PRIMARY KEY(id) also aliases, even with DESC.
	pkColumns := []int{}
	for i, column := range table.columns {
		if column.primaryKey {
			pkColumns = append(pkColumns, i)
		}
	}
	if len(pkColumns) == 1 {
		column := table.columns[pkColumns[0]]
		if strings.EqualFold(column.declType, "INTEGER") && !column.pkDesc {
			table.rowIDAlias = pkColumns[0]
		}
	}
	for _, constraint := range table.constraints {
		if constraint.primary && len(constraint.columns) == 1 {
			if index := table.columnIndex(constraint.columns[0].name); index >= 0 &&
				strings.EqualFold(table.columns[index].declType, "INTEGER") {
				table.rowIDAlias = index
			}
		}
	}
}

// autoIndexConstraints lists UNIQUE/PK constraints in the order SQLite
// creates sqlite_autoindex_* entries: column constraints in column order,
// then table constraints in declaration order.
func (t *sqliteTable) autoIndexConstraints() []sqliteConstraint {
	var constraints []sqliteConstraint
	for i, column := range t.columns {
		if (column.primaryKey && i != t.rowIDAlias) || column.unique {
			constraints = append(constraints, sqliteConstraint{
				columns: []sqliteIndexColumn{{name: column.name, desc: column.pkDesc, collate: column.collate}},
				primary: column.primaryKey,
			})
		}
	}
	for _, constraint := range t.constraints {
		if constraint.primary && len(constraint.columns) == 1 &&
			t.columnIndex(constraint.columns[0].name) == t.rowIDAlias && t.rowIDAlias >= 0 {
			continue
		}
		// Fill in column collations for table-level constraints.
		filled := constraint
		filled.columns = append([]sqliteIndexColumn(nil), constraint.columns...)
		for i, indexColumn := range filled.columns {
			if index := t.columnIndex(indexColumn.name); index >= 0 && indexColumn.collate == "BINARY" {
				filled.columns[i].collate = t.columns[index].collate
			}
		}
		constraints = append(constraints, filled)
	}
	return constraints
}

type sqliteIndexDef struct {
	entry   sqliteSchemaEntry
	table   *sqliteTable
	columns []sqliteIndexColumn
	unique  bool
}

func (db *sqliteDB) indexDefinitions() ([]sqliteIndexDef, error) {
	var defs []sqliteIndexDef
	autoCounters := map[string]int{}
	for _, entry := range db.schema {
		if entry.typ != "index" {
			continue
		}
		table := db.tables[strings.ToLower(entry.tblName)]
		if table == nil {
			return nil, sqliteCorrupt("index %s references a missing table", entry.name)
		}
		if entry.sqlNull {
			constraints := table.autoIndexConstraints()
			index := autoCounters[strings.ToLower(entry.tblName)]
			autoCounters[strings.ToLower(entry.tblName)]++
			if index >= len(constraints) {
				return nil, lRuntime("Luanti auth database has an index the Go backend cannot rebuild safely (%s); use the Python backend for offline player changes", entry.name)
			}
			defs = append(defs, sqliteIndexDef{entry: entry, table: table, columns: constraints[index].columns, unique: true})
			continue
		}
		def, err := parseCreateIndex(entry, table)
		if err != nil {
			return nil, err
		}
		defs = append(defs, def)
	}
	return defs, nil
}

func parseCreateIndex(entry sqliteSchemaEntry, table *sqliteTable) (sqliteIndexDef, error) {
	unsupported := lRuntime("Luanti auth database has an index the Go backend cannot rebuild safely (%s); use the Python backend for offline player changes", entry.name)
	sql := entry.sql
	upper := strings.ToUpper(sqliteStripQuoted(sql))
	unique := strings.Contains(upper, "CREATE UNIQUE INDEX")
	onIndex := strings.LastIndex(upper, " ON ")
	if onIndex < 0 {
		// Table name may be quoted; fall back to the parenthesis position.
		paren := strings.Index(sql, "(")
		if paren < 0 {
			return sqliteIndexDef{}, unsupported
		}
		onIndex = paren
	}
	group, after, ok := sqliteParenGroup(sql[onIndex:])
	if !ok {
		return sqliteIndexDef{}, unsupported
	}
	if sqliteWordRe("WHERE").MatchString(sqliteStripQuoted(after)) {
		return sqliteIndexDef{}, unsupported // partial index
	}
	columns, valid := sqliteParseIndexColumns(group)
	if !valid {
		return sqliteIndexDef{}, unsupported
	}
	for i, column := range columns {
		if index := table.columnIndex(column.name); index >= 0 {
			if table.columns[index].generated {
				return sqliteIndexDef{}, unsupported
			}
			if column.collate == "BINARY" {
				columns[i].collate = table.columns[index].collate
			}
		} else if !strings.EqualFold(column.name, "rowid") {
			return sqliteIndexDef{}, unsupported
		}
	}
	return sqliteIndexDef{entry: entry, table: table, columns: columns, unique: unique}, nil
}

// --- Value comparison and record encoding ---

func sqliteTypeRank(value sqliteValue) int {
	switch value.(type) {
	case nil:
		return 0
	case int64, float64:
		return 1
	case string:
		return 2
	case []byte:
		return 3
	default:
		return 2
	}
}

func sqliteCompareText(a, b, collate string) int {
	switch strings.ToUpper(collate) {
	case "NOCASE":
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	case "RTRIM":
		return strings.Compare(strings.TrimRight(a, " "), strings.TrimRight(b, " "))
	default:
		return strings.Compare(a, b)
	}
}

func sqliteCompareValues(a, b sqliteValue, collate string) int {
	rankA, rankB := sqliteTypeRank(a), sqliteTypeRank(b)
	if rankA != rankB {
		if rankA < rankB {
			return -1
		}
		return 1
	}
	switch rankA {
	case 0:
		return 0
	case 1:
		fa, fb := sqliteFloat(a), sqliteFloat(b)
		// Exact integer comparison when both are integers.
		if ia, ok := a.(int64); ok {
			if ib, ok := b.(int64); ok {
				if ia < ib {
					return -1
				} else if ia > ib {
					return 1
				}
				return 0
			}
		}
		if fa < fb {
			return -1
		} else if fa > fb {
			return 1
		}
		return 0
	case 2:
		return sqliteCompareText(a.(string), b.(string), collate)
	default:
		return bytes.Compare(a.([]byte), b.([]byte))
	}
}

func sqliteFloat(value sqliteValue) float64 {
	switch v := value.(type) {
	case int64:
		return float64(v)
	case float64:
		return v
	default:
		return 0
	}
}

func sqliteTruthy(value sqliteValue) bool {
	switch v := value.(type) {
	case nil:
		return false
	case int64:
		return v != 0
	case float64:
		return v != 0
	case string:
		return v != ""
	case []byte:
		return len(v) > 0
	default:
		return false
	}
}

func sqliteEncodeVarint(value int64) []byte {
	uv := uint64(value)
	if uv <= 0x7f {
		return []byte{byte(uv)}
	}
	var buffer [9]byte
	if uv > 0xffffffffffffff {
		buffer[8] = byte(uv)
		uv >>= 8
		for i := 7; i >= 0; i-- {
			buffer[i] = byte(uv&0x7f) | 0x80
			uv >>= 7
		}
		return append([]byte(nil), buffer[:]...)
	}
	length := 0
	for temp := uv; temp > 0; temp >>= 7 {
		length++
	}
	for i := length - 1; i >= 0; i-- {
		buffer[i] = byte(uv & 0x7f)
		if i < length-1 {
			buffer[i] |= 0x80
		}
		uv >>= 7
	}
	return append([]byte(nil), buffer[:length]...)
}

func sqliteSerialType(value sqliteValue) (int64, []byte) {
	switch v := value.(type) {
	case nil:
		return 0, nil
	case int64:
		switch {
		case v == 0:
			return 8, nil
		case v == 1:
			return 9, nil
		case v >= -128 && v <= 127:
			return 1, []byte{byte(v)}
		case v >= -32768 && v <= 32767:
			data := make([]byte, 2)
			binary.BigEndian.PutUint16(data, uint16(v))
			return 2, data
		case v >= -8388608 && v <= 8388607:
			return 3, []byte{byte(v >> 16), byte(v >> 8), byte(v)}
		case v >= -2147483648 && v <= 2147483647:
			data := make([]byte, 4)
			binary.BigEndian.PutUint32(data, uint32(v))
			return 4, data
		case v >= -140737488355328 && v <= 140737488355327:
			data := make([]byte, 6)
			for i := 5; i >= 0; i-- {
				data[i] = byte(v)
				v >>= 8
			}
			return 5, data
		default:
			data := make([]byte, 8)
			binary.BigEndian.PutUint64(data, uint64(v))
			return 6, data
		}
	case float64:
		data := make([]byte, 8)
		binary.BigEndian.PutUint64(data, math.Float64bits(v))
		return 7, data
	case string:
		return int64(13 + 2*len(v)), []byte(v)
	case []byte:
		return int64(12 + 2*len(v)), v
	default:
		text := fmt.Sprintf("%v", v)
		return int64(13 + 2*len(text)), []byte(text)
	}
}

func sqliteEncodeRecord(values []sqliteValue) []byte {
	var header, body []byte
	for _, value := range values {
		serial, data := sqliteSerialType(value)
		header = append(header, sqliteEncodeVarint(serial)...)
		body = append(body, data...)
	}
	// Header length includes its own varint; iterate to a fixed point.
	headerLen := len(header) + 1
	for len(sqliteEncodeVarint(int64(headerLen)))+len(header) != headerLen {
		headerLen = len(sqliteEncodeVarint(int64(headerLen))) + len(header)
	}
	record := append(sqliteEncodeVarint(int64(headerLen)), header...)
	return append(record, body...)
}

// --- Btree bulk builder for the rebuilt database ---

type sqliteCell struct {
	rowID   int64 // table leaf / table interior key
	payload []byte
}

type sqliteNode struct {
	index    bool
	leaf     bool
	cells    []sqliteCell
	children []*sqliteNode
	maxRowID int64
	page     int
	// overflow first-page numbers per cell, filled during assignment
	overflow []int
}

func (db *sqliteDB) cellSize(cell sqliteCell, index, leaf bool) int {
	if index {
		local := db.localPayload(len(cell.payload), false)
		size := len(sqliteEncodeVarint(int64(len(cell.payload)))) + local
		if local < len(cell.payload) {
			size += 4
		}
		if !leaf {
			size += 4
		}
		return size
	}
	if !leaf {
		return 4 + len(sqliteEncodeVarint(cell.rowID))
	}
	local := db.localPayload(len(cell.payload), true)
	size := len(sqliteEncodeVarint(int64(len(cell.payload)))) +
		len(sqliteEncodeVarint(cell.rowID)) + local
	if local < len(cell.payload) {
		size += 4
	}
	return size
}

func (db *sqliteDB) overflowPages(payloadLen int, tableLeaf bool) int {
	local := db.localPayload(payloadLen, tableLeaf)
	if local >= payloadLen {
		return 0
	}
	remaining := payloadLen - local
	perPage := db.pageSize - 4
	return (remaining + perPage - 1) / perPage
}

// buildTableBtree packs rowid-sorted records into a table btree.
func (db *sqliteDB) buildTableBtree(records []sqliteRecord, capacity int) *sqliteNode {
	cells := make([]sqliteCell, len(records))
	for i, record := range records {
		cells[i] = sqliteCell{rowID: record.rowID, payload: sqliteEncodeRecord(record.values)}
	}
	var leaves []*sqliteNode
	current := &sqliteNode{leaf: true}
	used := 8
	flush := func() {
		if len(current.cells) > 0 {
			current.maxRowID = current.cells[len(current.cells)-1].rowID
			leaves = append(leaves, current)
			current = &sqliteNode{leaf: true}
			used = 8
		}
	}
	for _, cell := range cells {
		size := db.cellSize(cell, false, true) + 2
		if len(current.cells) > 0 && used+size > capacity {
			flush()
		}
		current.cells = append(current.cells, cell)
		used += size
	}
	flush()
	if len(leaves) == 0 {
		return &sqliteNode{leaf: true}
	}
	nodes := leaves
	for len(nodes) > 1 {
		var parents []*sqliteNode
		for start := 0; start < len(nodes); {
			parent := &sqliteNode{}
			used := 12
			end := start
			for end < len(nodes) {
				// Interior cells exist for every child except the rightmost.
				extra := 0
				if end > start {
					extra = db.cellSize(sqliteCell{rowID: nodes[end-1].maxRowID}, false, false) + 2
				}
				if end-start >= 2 && used+extra > capacity {
					break
				}
				used += extra
				end++
			}
			if end-start < 2 {
				end = start + 2
			}
			parent.children = nodes[start:end]
			for _, child := range parent.children[:len(parent.children)-1] {
				parent.cells = append(parent.cells, sqliteCell{rowID: child.maxRowID})
			}
			parent.maxRowID = parent.children[len(parent.children)-1].maxRowID
			parents = append(parents, parent)
			start = end
		}
		nodes = parents
	}
	return nodes[0]
}

// buildIndexBtree packs sorted index entries; separator entries move up
// into interior cells and are not duplicated in leaves.
func (db *sqliteDB) buildIndexBtree(entries [][]sqliteValue, capacity int) *sqliteNode {
	cells := make([]sqliteCell, len(entries))
	for i, entry := range entries {
		cells[i] = sqliteCell{payload: sqliteEncodeRecord(entry)}
	}
	if len(cells) == 0 {
		return &sqliteNode{index: true, leaf: true}
	}
	var nodes []*sqliteNode
	var separators []sqliteCell
	index := 0
	for index < len(cells) {
		leaf := &sqliteNode{index: true, leaf: true}
		used := 8
		for index < len(cells) {
			size := db.cellSize(cells[index], true, true) + 2
			if len(leaf.cells) > 0 && used+size > capacity {
				break
			}
			leaf.cells = append(leaf.cells, cells[index])
			used += size
			index++
		}
		nodes = append(nodes, leaf)
		if index < len(cells) {
			separators = append(separators, cells[index])
			index++
		}
	}
	for len(nodes) > 1 {
		var parents []*sqliteNode
		var promoted []sqliteCell
		start := 0
		for start < len(nodes) {
			used := 12
			end := start + 1
			for end < len(nodes) {
				extra := db.cellSize(separators[end-1], true, false) + 2
				if end-start >= 2 && used+extra > capacity {
					break
				}
				used += extra
				end++
			}
			if end-start < 2 && end < len(nodes) {
				end = start + 2
			}
			parent := &sqliteNode{index: true, children: nodes[start:end]}
			parent.cells = append(parent.cells, separators[start:end-1]...)
			parents = append(parents, parent)
			if end < len(nodes) {
				promoted = append(promoted, separators[end-1])
			}
			start = end
		}
		nodes = parents
		separators = promoted
	}
	return nodes[0]
}

func (db *sqliteDB) nodePageCount(node *sqliteNode) int {
	count := 1
	for _, cell := range node.cells {
		if node.index || node.leaf {
			count += db.overflowPages(len(cell.payload), !node.index)
		}
	}
	for _, child := range node.children {
		count += db.nodePageCount(child)
	}
	return count
}

// assignPages numbers a btree starting at firstPage (its root) and renders
// every page into the pages map. Returns the next free page number.
func (db *sqliteDB) assignPages(node *sqliteNode, firstPage int, pages map[int][]byte, headerOffset int) int {
	next := firstPage
	var assign func(n *sqliteNode)
	assign = func(n *sqliteNode) {
		n.page = next
		next++
		n.overflow = make([]int, len(n.cells))
		for i, cell := range n.cells {
			if n.index || n.leaf {
				if count := db.overflowPages(len(cell.payload), !n.index); count > 0 {
					n.overflow[i] = next
					next += count
				}
			}
		}
		for _, child := range n.children {
			assign(child)
		}
	}
	assign(node)
	var render func(n *sqliteNode, offset int)
	render = func(n *sqliteNode, offset int) {
		pages[n.page] = db.renderNode(n, offset)
		for i, cell := range n.cells {
			if n.overflow[i] > 0 {
				db.renderOverflow(cell.payload, !n.index, n.overflow[i], pages)
			}
		}
		for _, child := range n.children {
			render(child, 0)
		}
	}
	render(node, headerOffset)
	return next
}

func (db *sqliteDB) renderOverflow(payload []byte, tableLeaf bool, firstPage int, pages map[int][]byte) {
	local := db.localPayload(len(payload), tableLeaf)
	rest := payload[local:]
	pageNumber := firstPage
	for len(rest) > 0 {
		page := make([]byte, db.pageSize)
		chunk := db.pageSize - 4
		if len(rest) <= chunk {
			copy(page[4:], rest)
			rest = nil
		} else {
			copy(page[4:], rest[:chunk])
			rest = rest[chunk:]
			binary.BigEndian.PutUint32(page[0:4], uint32(pageNumber+1))
		}
		pages[pageNumber] = page
		pageNumber++
	}
}

func (db *sqliteDB) renderNode(node *sqliteNode, headerOffset int) []byte {
	page := make([]byte, db.pageSize)
	headerSize := 8
	pageType := byte(0x0d)
	if node.index && node.leaf {
		pageType = 0x0a
	} else if node.index {
		pageType = 0x02
		headerSize = 12
	} else if !node.leaf {
		pageType = 0x05
		headerSize = 12
	}
	page[headerOffset] = pageType
	binary.BigEndian.PutUint16(page[headerOffset+3:], uint16(len(node.cells)))
	if !node.leaf && len(node.children) > 0 {
		binary.BigEndian.PutUint32(page[headerOffset+8:], uint32(node.children[len(node.children)-1].page))
	}
	contentStart := db.pageSize
	pointerBase := headerOffset + headerSize
	for i, cell := range node.cells {
		var encoded []byte
		if !node.index && !node.leaf {
			encoded = make([]byte, 4)
			binary.BigEndian.PutUint32(encoded, uint32(node.children[i].page))
			encoded = append(encoded, sqliteEncodeVarint(cell.rowID)...)
		} else {
			if node.index && !node.leaf {
				child := make([]byte, 4)
				binary.BigEndian.PutUint32(child, uint32(node.children[i].page))
				encoded = append(encoded, child...)
			}
			encoded = append(encoded, sqliteEncodeVarint(int64(len(cell.payload)))...)
			if !node.index {
				encoded = append(encoded, sqliteEncodeVarint(cell.rowID)...)
			}
			local := db.localPayload(len(cell.payload), !node.index)
			encoded = append(encoded, cell.payload[:local]...)
			if local < len(cell.payload) {
				overflow := make([]byte, 4)
				binary.BigEndian.PutUint32(overflow, uint32(node.overflow[i]))
				encoded = append(encoded, overflow...)
			}
		}
		contentStart -= len(encoded)
		copy(page[contentStart:], encoded)
		binary.BigEndian.PutUint16(page[pointerBase+2*i:], uint16(contentStart))
	}
	encodedStart := contentStart
	if encodedStart == 65536 {
		encodedStart = 0
	}
	binary.BigEndian.PutUint16(page[headerOffset+5:], uint16(encodedStart))
	return page
}

// writeRebuilt replaces the database with a freshly built file containing
// the same schema and records. It refuses layouts it cannot reproduce
// faithfully instead of risking corruption.
func (db *sqliteDB) writeRebuilt(path string) error {
	unsupported := func(what string) error {
		return lRuntime("Luanti auth database %s; use the Python backend for offline player changes", what)
	}
	if db.walPresent || db.writeVersion == 2 || db.readVersion == 2 {
		return unsupported("is in WAL mode and must be checkpointed first")
	}
	if db.reserved != 0 {
		return unsupported("uses reserved page space the Go backend cannot rebuild")
	}
	if db.autoVacuum != 0 {
		return unsupported("uses auto-vacuum the Go backend cannot rebuild")
	}
	for _, table := range db.tableOrder {
		if table.virtual {
			return unsupported("contains a virtual table the Go backend cannot rebuild")
		}
		if table.withoutRowID {
			return unsupported("contains a WITHOUT ROWID table the Go backend cannot rebuild")
		}
	}
	indexDefs, err := db.indexDefinitions()
	if err != nil {
		return err
	}
	// Build every table and index btree first; schema records need the
	// resulting root page numbers.
	trees := map[string]*sqliteNode{} // schema entry name -> btree
	for _, table := range db.tableOrder {
		if table.rootPage <= 0 && len(table.records) == 0 && strings.EqualFold(table.name, "sqlite_sequence") {
			// Still needs a root page in the rebuilt file.
		}
		trees["table:"+strings.ToLower(table.name)] = db.buildTableBtree(table.records, db.pageSize)
	}
	for _, def := range indexDefs {
		entries := db.indexEntries(def)
		trees["index:"+strings.ToLower(def.entry.name)] = db.buildIndexBtree(entries, db.pageSize)
	}
	// Iterate: schema btree size depends on root page numbers and vice versa.
	schemaPages := 1
	var pages map[int][]byte
	var totalPages int
	for iteration := 0; iteration < 8; iteration++ {
		rootPages := map[string]int{}
		next := 1 + schemaPages
		for _, entry := range db.schema {
			key := entry.typ + ":" + strings.ToLower(entry.name)
			if tree, ok := trees[key]; ok {
				rootPages[key] = next
				next += db.nodePageCount(tree)
			}
		}
		var schemaRecords []sqliteRecord
		for i, entry := range db.schema {
			rootPage := 0
			if assigned, ok := rootPages[entry.typ+":"+strings.ToLower(entry.name)]; ok {
				rootPage = assigned
			}
			var sqlValue sqliteValue
			if !entry.sqlNull {
				sqlValue = entry.sql
			}
			schemaRecords = append(schemaRecords, sqliteRecord{
				rowID:  int64(i + 1),
				values: []sqliteValue{entry.typ, entry.name, entry.tblName, int64(rootPage), sqlValue},
			})
		}
		schemaTree := db.buildTableBtree(schemaRecords, db.pageSize-100)
		if db.nodePageCount(schemaTree) != schemaPages {
			schemaPages = db.nodePageCount(schemaTree)
			continue
		}
		pages = map[int][]byte{}
		db.assignPages(schemaTree, 1, pages, 100)
		for _, entry := range db.schema {
			key := entry.typ + ":" + strings.ToLower(entry.name)
			if tree, ok := trees[key]; ok {
				db.assignPages(tree, rootPages[key], pages, 0)
			}
		}
		totalPages = next - 1
		break
	}
	if pages == nil {
		return unsupported("could not be rebuilt consistently")
	}
	// Database header on page 1.
	header := make([]byte, 100)
	copy(header, "SQLite format 3\x00")
	pageSizeField := db.pageSize
	if pageSizeField == 65536 {
		pageSizeField = 1
	}
	binary.BigEndian.PutUint16(header[16:18], uint16(pageSizeField))
	header[18] = 1
	header[19] = 1
	header[20] = 0
	header[21] = 64
	header[22] = 32
	header[23] = 32
	changeCounter := db.changeCounter + 1
	binary.BigEndian.PutUint32(header[24:28], changeCounter)
	binary.BigEndian.PutUint32(header[28:32], uint32(totalPages))
	binary.BigEndian.PutUint32(header[40:44], db.schemaCookie)
	schemaFormat := db.schemaFormat
	if schemaFormat == 0 {
		schemaFormat = 4
	}
	binary.BigEndian.PutUint32(header[44:48], schemaFormat)
	binary.BigEndian.PutUint32(header[48:52], db.cacheSize)
	binary.BigEndian.PutUint32(header[56:60], 1) // UTF-8
	binary.BigEndian.PutUint32(header[60:64], db.userVersion)
	binary.BigEndian.PutUint32(header[68:72], db.appID)
	binary.BigEndian.PutUint32(header[92:96], changeCounter)
	version := db.sqliteVersion
	if version == 0 {
		version = 3045001
	}
	binary.BigEndian.PutUint32(header[96:100], version)
	copy(pages[1], header)
	var content bytes.Buffer
	for page := 1; page <= totalPages; page++ {
		data, ok := pages[page]
		if !ok {
			data = make([]byte, db.pageSize)
		}
		content.Write(data)
	}
	return sqliteWritePreserving(path, content.Bytes())
}

func sqliteWritePreserving(path string, data []byte) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return luantiOSError(err)
	}
	parent := filepath.Dir(path)
	tmp, err := os.CreateTemp(parent, ".luanti-auth-*")
	if err != nil {
		return luantiOSError(err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return luantiOSError(err)
	}
	if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return luantiOSError(err)
	}
	if uid, gid := luantiOwner(fi); uid >= 0 {
		_ = tmp.Chown(uid, gid)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return luantiOSError(err)
	}
	if err := tmp.Close(); err != nil {
		return luantiOSError(err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return luantiOSError(err)
	}
	if dir, err := os.Open(parent); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func (db *sqliteDB) indexEntries(def sqliteIndexDef) [][]sqliteValue {
	entries := make([][]sqliteValue, 0, len(def.table.records))
	for _, record := range def.table.records {
		entry := make([]sqliteValue, 0, len(def.columns)+1)
		for _, column := range def.columns {
			if strings.EqualFold(column.name, "rowid") {
				entry = append(entry, record.rowID)
			} else {
				entry = append(entry, def.table.value(record, def.table.columnIndex(column.name)))
			}
		}
		entry = append(entry, record.rowID)
		entries = append(entries, entry)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		for c, column := range def.columns {
			cmp := sqliteCompareValues(entries[i][c], entries[j][c], column.collate)
			if column.desc {
				cmp = -cmp
			}
			if cmp != 0 {
				return cmp < 0
			}
		}
		return entries[i][len(entries[i])-1].(int64) < entries[j][len(entries[j])-1].(int64)
	})
	return entries
}

// --- Player operations on auth.sqlite ---

func (db *sqliteDB) authTable() (*sqliteTable, error) {
	table := db.tables["auth"]
	if table == nil {
		return nil, lValue("Authentication database has no expected auth table")
	}
	return table, nil
}

func sqlitePlayerList(path string) ([]any, error) {
	db, err := sqliteOpen(path)
	if err != nil {
		return nil, err
	}
	auth, err := db.authTable()
	if err != nil {
		return nil, err
	}
	nameCol, passwordCol := auth.columnIndex("name"), auth.columnIndex("password")
	if nameCol < 0 || passwordCol < 0 {
		return nil, lValue("Authentication table has an unsupported schema")
	}
	idCol := auth.columnIndex("id")
	lastCol := auth.columnIndex("last_login")
	privilegesByID := map[int64][]string{}
	if privileges := db.tables["user_privileges"]; privileges != nil && idCol >= 0 {
		privID, privName := privileges.columnIndex("id"), privileges.columnIndex("privilege")
		if privID >= 0 && privName >= 0 {
			type pair struct {
				id        int64
				privilege string
			}
			var pairs []pair
			for _, record := range privileges.records {
				id, idOK := privileges.value(record, privID).(int64)
				privilege, privOK := privileges.value(record, privName).(string)
				if idOK && privOK {
					pairs = append(pairs, pair{id, privilege})
				}
			}
			collate := privileges.columns[privName].collate
			sort.SliceStable(pairs, func(i, j int) bool {
				return sqliteCompareText(pairs[i].privilege, pairs[j].privilege, collate) < 0
			})
			for _, pair := range pairs {
				privilegesByID[pair.id] = append(privilegesByID[pair.id], pair.privilege)
			}
		}
	}
	type playerRow struct {
		name   string
		player map[string]any
	}
	var rows []playerRow
	for _, record := range auth.records {
		name, ok := auth.value(record, nameCol).(string)
		if !ok || !luantiPlayerRe.MatchString(name) {
			continue
		}
		var lastLogin sqliteValue
		if lastCol >= 0 {
			lastLogin = auth.value(record, lastCol)
			if blob, isBlob := lastLogin.([]byte); isBlob {
				lastLogin = string(blob)
			}
		}
		privileges := []string{}
		if idCol >= 0 {
			if id, ok := auth.value(record, idCol).(int64); ok {
				if found := privilegesByID[id]; found != nil {
					privileges = found
				}
			}
		}
		rows = append(rows, playerRow{name, map[string]any{
			"name":         name,
			"password_set": sqliteTruthy(auth.value(record, passwordCol)),
			"last_login":   lastLogin,
			"privileges":   privileges,
			"online":       nil,
		}})
	}
	collate := auth.columns[nameCol].collate
	sort.SliceStable(rows, func(i, j int) bool {
		return sqliteCompareText(rows[i].name, rows[j].name, collate) < 0
	})
	players := []any{}
	for _, row := range rows {
		players = append(players, row.player)
	}
	return players, nil
}

func (db *sqliteDB) findPlayer(auth *sqliteTable, name string) int {
	nameCol := auth.columnIndex("name")
	if nameCol < 0 {
		return -1
	}
	collate := auth.columns[nameCol].collate
	for i, record := range auth.records {
		if existing, ok := auth.value(record, nameCol).(string); ok &&
			sqliteCompareText(existing, name, collate) == 0 {
			return i
		}
	}
	return -1
}

func (db *sqliteDB) checkPlayerAdd(name string) error {
	auth, err := db.authTable()
	if err != nil {
		return err
	}
	if auth.columnIndex("name") < 0 || auth.columnIndex("password") < 0 {
		return lValue("Authentication table has an unsupported schema")
	}
	if db.findPlayer(auth, name) >= 0 {
		return lExists("Player already exists")
	}
	return nil
}

func sqliteDefaultValue(column sqliteColumn) (sqliteValue, error) {
	if !column.hasDefault {
		return nil, nil
	}
	raw := strings.TrimSpace(column.defaultRaw)
	for len(raw) >= 2 && raw[0] == '(' && raw[len(raw)-1] == ')' {
		raw = strings.TrimSpace(raw[1 : len(raw)-1])
	}
	upper := strings.ToUpper(raw)
	switch upper {
	case "NULL":
		return nil, nil
	case "TRUE":
		return int64(1), nil
	case "FALSE":
		return int64(0), nil
	case "CURRENT_TIME", "CURRENT_DATE", "CURRENT_TIMESTAMP":
		return nil, lRuntime("Luanti auth table has a default value the Go backend cannot reproduce (%s); use the Python backend for offline player changes", column.name)
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'"), nil
	}
	if len(raw) >= 3 && (raw[0] == 'x' || raw[0] == 'X') && raw[1] == '\'' {
		hex := raw[2 : len(raw)-1]
		data := make([]byte, 0, len(hex)/2)
		for i := 0; i+2 <= len(hex); i += 2 {
			value, err := strconv.ParseUint(hex[i:i+2], 16, 8)
			if err != nil {
				return nil, lRuntime("Luanti auth table has a default value the Go backend cannot reproduce (%s)", column.name)
			}
			data = append(data, byte(value))
		}
		return data, nil
	}
	if value, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return value, nil
	}
	if value, err := strconv.ParseFloat(raw, 64); err == nil {
		return value, nil
	}
	return nil, lRuntime("Luanti auth table has a default value the Go backend cannot reproduce (%s); use the Python backend for offline player changes", column.name)
}

func (db *sqliteDB) insertPlayer(name string) error {
	auth, err := db.authTable()
	if err != nil {
		return err
	}
	for _, column := range auth.columns {
		if column.generated {
			return lRuntime("Luanti auth table has a generated column the Go backend cannot rebuild safely; use the Python backend for offline player changes")
		}
	}
	var maxRowID int64
	for _, record := range auth.records {
		if record.rowID > maxRowID {
			maxRowID = record.rowID
		}
	}
	newRowID := maxRowID + 1
	if auth.autoIncr {
		if sequence := db.tables["sqlite_sequence"]; sequence != nil {
			nameCol, seqCol := sequence.columnIndex("name"), sequence.columnIndex("seq")
			if nameCol >= 0 && seqCol >= 0 {
				for _, record := range sequence.records {
					if seqName, ok := sequence.value(record, nameCol).(string); ok &&
						strings.EqualFold(seqName, auth.name) {
						if seq, ok := sequence.value(record, seqCol).(int64); ok && seq >= newRowID {
							newRowID = seq + 1
						}
					}
				}
			}
		}
	}
	values := make([]sqliteValue, len(auth.columns))
	for i, column := range auth.columns {
		switch {
		case i == auth.rowIDAlias:
			values[i] = nil
		case strings.EqualFold(column.name, "name"):
			values[i] = name
		case strings.EqualFold(column.name, "password"):
			values[i] = ""
		case strings.EqualFold(column.name, "last_login"):
			values[i] = int64(0)
		default:
			value, err := sqliteDefaultValue(column)
			if err != nil {
				return err
			}
			values[i] = value
		}
	}
	record := sqliteRecord{rowID: newRowID, values: values}
	// Unique index violations other than the pre-checked name would fail
	// the Python INSERT; refuse the same way instead of writing a
	// database that violates its own indexes.
	indexDefs, err := db.indexDefinitions()
	if err != nil {
		return err
	}
	for _, def := range indexDefs {
		if !def.unique || def.table != auth {
			continue
		}
		for _, existing := range auth.records {
			duplicate := true
			for _, column := range def.columns {
				index := auth.columnIndex(column.name)
				var newValue, oldValue sqliteValue
				if strings.EqualFold(column.name, "rowid") {
					newValue, oldValue = newRowID, existing.rowID
				} else {
					newValue = auth.value(record, index)
					oldValue = auth.value(existing, index)
				}
				if newValue == nil || oldValue == nil ||
					sqliteCompareValues(newValue, oldValue, column.collate) != 0 {
					duplicate = false
					break
				}
			}
			if duplicate {
				return &luantiErr{status: 500, msg: "Luanti operation failed safely"}
			}
		}
	}
	auth.records = append(auth.records, record)
	sort.Slice(auth.records, func(i, j int) bool { return auth.records[i].rowID < auth.records[j].rowID })
	if auth.autoIncr {
		if sequence := db.tables["sqlite_sequence"]; sequence != nil {
			nameCol, seqCol := sequence.columnIndex("name"), sequence.columnIndex("seq")
			if nameCol >= 0 && seqCol >= 0 {
				found := false
				for i, existing := range sequence.records {
					if seqName, ok := sequence.value(existing, nameCol).(string); ok &&
						strings.EqualFold(seqName, auth.name) {
						for len(sequence.records[i].values) <= seqCol {
							sequence.records[i].values = append(sequence.records[i].values, nil)
						}
						sequence.records[i].values[seqCol] = newRowID
						found = true
					}
				}
				if !found {
					values := make([]sqliteValue, len(sequence.columns))
					values[nameCol] = auth.name
					values[seqCol] = newRowID
					var maxSeqRowID int64
					for _, existing := range sequence.records {
						if existing.rowID > maxSeqRowID {
							maxSeqRowID = existing.rowID
						}
					}
					sequence.records = append(sequence.records, sqliteRecord{rowID: maxSeqRowID + 1, values: values})
				}
			}
		}
	}
	return nil
}

func (db *sqliteDB) deletePlayer(name string) error {
	auth, err := db.authTable()
	if err != nil {
		return err
	}
	if auth.columnIndex("id") < 0 || auth.columnIndex("name") < 0 {
		return lValue("Authentication table has an unsupported deletion schema")
	}
	index := db.findPlayer(auth, name)
	if index < 0 {
		return lNotFound("Player record was not found")
	}
	playerID, _ := auth.value(auth.records[index], auth.columnIndex("id")).(int64)
	auth.records = append(auth.records[:index], auth.records[index+1:]...)
	if privileges := db.tables["user_privileges"]; privileges != nil {
		privID := privileges.columnIndex("id")
		if privID >= 0 {
			kept := privileges.records[:0]
			for _, record := range privileges.records {
				if id, ok := privileges.value(record, privID).(int64); !ok || id != playerID {
					kept = append(kept, record)
				}
			}
			privileges.records = kept
		}
	}
	return nil
}
