/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package leasefile reads the memfile lease files of a running Kea DHCPv4
// server as evidence of the leases it holds, for servers that have no
// control socket the operator can ask (pods rendered before template
// revision 6).
//
// A memfile lease file is a journal: Kea appends a row for every lease it
// hands out, renews, changes or deletes, and its lease file cleanup (LFC)
// rewrites the journal in the background through a fixed sequence of files.
// The number of rows therefore says nothing about the leases. This package
// replays the files the way Kea itself loads them when it starts
// (Memfile_LeaseMgr::loadLeasesFromFiles and LeaseFileLoader::load of Kea
// 3.0.2), and yields the lease each address ends up with.
//
// Everything here fails closed: files that changed while they were read, a
// row that does not parse, a column that is missing, a file that is too
// large or that is not where the server's configuration says, all yield an
// *Unavailable error and no leases.
package leasefile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	// DataDir is where Kea 3.0 keeps memfile lease files; it accepts no other
	// directory. The operator mounts the lease volume there.
	DataDir = "/var/lib/kea"
	// defaultName is Kea's name for the DHCPv4 lease file.
	defaultName = "kea-leases4.csv"
	// MaxBytes bounds the lease files the operator reads from one server.
	// The journal of a server with tens of thousands of leases fits; a larger
	// one is not read at all.
	MaxBytes = 16 << 20
	// MaxOutput bounds the output of InspectCommand: the files and the few
	// lines around them.
	MaxOutput = MaxBytes + 64<<10
)

// Unavailable says why a server's lease files are no evidence.
type Unavailable struct {
	Reason string
	// Settled: nothing the servers do by themselves changes this (the
	// server's settings rule the evidence out). Otherwise looking again
	// later can succeed.
	Settled bool
}

func (e *Unavailable) Error() string { return e.Reason }

func unavailable(format string, args ...any) error {
	return &Unavailable{Reason: fmt.Sprintf(format, args...)}
}

func settled(format string, args ...any) error {
	return &Unavailable{Reason: fmt.Sprintf(format, args...), Settled: true}
}

var fileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Location returns the path of the DHCPv4 lease file of a server from the
// configuration it was started with (the rendered Kea configuration, as it
// is in the pod).
func Location(config []byte) (string, error) {
	var cfg struct {
		Dhcp4 *struct {
			LeaseDatabase *struct {
				Type    string `json:"type"`
				Persist *bool  `json:"persist"`
				Name    string `json:"name"`
			} `json:"lease-database"`
			SanityChecks *struct {
				LeaseChecks string `json:"lease-checks"`
			} `json:"sanity-checks"`
		} `json:"Dhcp4"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil || cfg.Dhcp4 == nil {
		return "", unavailable("the configuration in the pod is not a DHCPv4 configuration in plain JSON")
	}
	if sc := cfg.Dhcp4.SanityChecks; sc != nil {
		switch sc.LeaseChecks {
		case "", "none", "warn":
		default:
			// Kea then drops or changes leases when it loads the files, so the
			// files do not say what it holds.
			return "", settled("sanity-checks.lease-checks is %q: the server changes leases when it loads its lease files", sc.LeaseChecks)
		}
	}
	name := defaultName
	if db := cfg.Dhcp4.LeaseDatabase; db != nil {
		if db.Type != "" && db.Type != "memfile" {
			return "", settled("the lease database is %s, not a memfile", db.Type)
		}
		if db.Persist != nil && !*db.Persist {
			return "", settled("lease-database.persist is false: the server writes no lease file")
		}
		if db.Name != "" {
			name = db.Name
		}
	}
	if strings.Contains(name, "/") {
		if path.Dir(path.Clean(name)) != DataDir {
			return "", settled("the lease file %q is not in %s", name, DataDir)
		}
		name = path.Base(path.Clean(name))
	}
	if !fileName.MatchString(name) {
		return "", settled("the lease file name %q has characters the operator does not pass to a shell", name)
	}
	return DataDir + "/" + name, nil
}

// Framing of the output of InspectCommand.
const (
	magic      = "kea-lease-files 1"
	current    = "current"
	suffixPrev = ".2"
	suffixCopy = ".1"
	suffixDone = ".completed"
	// Files of a cleanup that is running; Kea never loads them.
	suffixOutput = ".output"
	suffixPID    = ".pid"
)

// InspectCommand is the command the operator runs in a Kea container to read
// the lease files at path (from Location): the fixed script below, with the
// path as its only argument. It prints the files that exist with their inode,
// size and modification time, the bytes of each file Kea would load, the list
// of files once more, and then the container's clock. Kea keeps serving and
// writing meanwhile; Parse uses the two lists to tell whether what was read
// belongs together. The clock is read last, so that nothing the server wrote
// into what was read is later than it.
func InspectCommand(file string) []string {
	return []string{"sh", "-c", inspectScript, "kea-lease-files", file}
}

var inspectScript = strings.Join([]string{
	`f=$1`,
	`entries() {`,
	`for s in '' .1 .2 .completed .output .pid; do`,
	`if [ -e "$f$s" ]; then stat -c "entry ${s:-current} %i %s %Y" "$f$s" 2>/dev/null; fi`,
	`done`,
	`echo end`,
	`}`,
	`echo '` + magic + `'`,
	`entries`,
	`total=0`,
	`for s in .completed .2 .1 ''; do`,
	`[ -f "$f$s" ] || continue`,
	`n=$(stat -c %s "$f$s" 2>/dev/null) || continue`,
	`total=$((total+n))`,
	`if [ "$total" -gt ` + strconv.Itoa(MaxBytes) + ` ]; then echo "too-large $total"; exit 0; fi`,
	`echo "file ${s:-current} $n"`,
	`head -c "$n" "$f$s" 2>/dev/null`,
	`echo`,
	`done`,
	`echo files-end`,
	`entries`,
	`echo "now $(date +%s)"`,
}, "\n")

// Read reads the lease files of the server that was started with config: it
// finds the lease file with Location, runs InspectCommand through run, which
// executes a command in the server's container and returns up to max bytes
// of its output, and parses what it printed.
func Read(config []byte, run func(command []string, max int) ([]byte, error)) (*Snapshot, error) {
	file, err := Location(config)
	if err != nil {
		return nil, err
	}
	out, err := run(InspectCommand(file), MaxOutput)
	if err != nil {
		return nil, err
	}
	return Parse(out)
}

// Lease states of Kea that matter here.
const (
	StateDefault  = 0
	StateDeclined = 1
)

// Lease is the last record of an address in a server's lease files.
type Lease struct {
	Address  string
	HWAddr   string
	ClientID string
	// ValidLifetime and Expire are as in the file: Expire is the client's last
	// transaction time plus the lifetime, in seconds since the epoch.
	ValidLifetime uint32
	Expire        uint64
	SubnetID      uint32
	State         uint32
}

// CLTT is when the client last obtained or renewed the lease.
func (l Lease) CLTT() int64 { return int64(l.Expire) - int64(l.ValidLifetime) }

// Snapshot is what a server's lease files say.
type Snapshot struct {
	// Now is the server's clock when the files had been read: nothing the
	// server itself wrote into them is dated later.
	Now int64
	// Leases is the record each address ends up with.
	Leases map[string]Lease
	// Rows is the number of journal rows replayed.
	Rows int
	// Cleanup: files of a lease file cleanup that had not finished were
	// there, and were read the way Kea would load them.
	Cleanup bool
}

// entry is one file of the listing.
type entry struct {
	inode, size, mtime string
}

// changed is the error for output that does not describe one state of the
// lease files.
func changed(what string) error {
	return unavailable("the lease files could not be read in one piece (%s); a lease file cleanup may have been running", what)
}

// Parse reads the output of InspectCommand.
func Parse(out []byte) (*Snapshot, error) {
	r := &reader{rest: out}
	if line, ok := r.line(); !ok || line != magic {
		return nil, unavailable("the lease files could not be listed")
	}
	before, ok := r.entries()
	if !ok {
		return nil, changed("incomplete file list")
	}
	files, err := r.files()
	if err != nil {
		return nil, err
	}
	after, ok := r.entries()
	if !ok {
		return nil, changed("incomplete file list")
	}
	line, ok := r.line()
	nowText, isNow := strings.CutPrefix(line, "now ")
	now, err := strconv.ParseInt(nowText, 10, 64)
	if !ok || !isNow || err != nil || now <= 0 || len(r.rest) != 0 {
		return nil, changed("no clock reading")
	}
	if err := sameFiles(before, after, files); err != nil {
		return nil, err
	}

	// Kea's order: the finished cleanup if there is one, otherwise the
	// previous cleanup's result and the journal set aside for the next; then
	// the journal it appends to.
	order := []string{suffixPrev, suffixCopy, current}
	if _, done := files[suffixDone]; done {
		order = []string{suffixDone, current}
	}
	s := &Snapshot{Now: now, Leases: map[string]Lease{}}
	for _, name := range []string{suffixCopy, suffixDone, suffixOutput, suffixPID} {
		if _, ok := before[name]; ok {
			s.Cleanup = true
		}
	}
	for _, name := range order {
		data, ok := files[name]
		if !ok {
			continue
		}
		if err := s.replay(name, data); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// sameFiles checks that the files listed before and after the reading are
// one state of the lease files, and that each was read.
func sameFiles(before, after map[string]entry, files map[string][]byte) error {
	// The files Kea only reads never change under their name; the one it
	// appends to must still be the same file.
	for _, name := range []string{suffixCopy, suffixPrev, suffixDone} {
		if before[name] != after[name] {
			return changed("file " + name + " changed")
		}
	}
	cur, ok := before[current]
	if !ok {
		return unavailable("the server has no lease file where its configuration says")
	}
	if later, ok := after[current]; !ok || later.inode != cur.inode {
		return changed("the lease file was rotated")
	}
	for _, name := range []string{current, suffixCopy, suffixPrev, suffixDone} {
		if _, listed := before[name]; !listed {
			continue
		}
		if _, read := files[name]; !read {
			return changed("file " + name + " disappeared")
		}
	}
	return nil
}

type reader struct{ rest []byte }

func (r *reader) line() (string, bool) {
	i := bytes.IndexByte(r.rest, '\n')
	if i < 0 {
		return "", false
	}
	line := string(r.rest[:i])
	r.rest = r.rest[i+1:]
	return line, true
}

// entries reads a file list up to its end line.
func (r *reader) entries() (map[string]entry, bool) {
	out := map[string]entry{}
	for {
		line, ok := r.line()
		if !ok {
			return nil, false
		}
		if line == "end" {
			return out, true
		}
		f := strings.Fields(line)
		if len(f) != 5 || f[0] != "entry" {
			return nil, false
		}
		out[f[1]] = entry{inode: f[2], size: f[3], mtime: f[4]}
	}
}

// columns Parse needs; a file without one of them is not read.
var required = []string{"address", "hwaddr", "client_id", "valid_lifetime", "expire", "subnet_id", "state"}

// files reads the printed files up to the line that ends them, by name.
func (r *reader) files() (map[string][]byte, error) {
	files := map[string][]byte{}
	for {
		line, ok := r.line()
		if !ok {
			return nil, changed("output cut short")
		}
		if line == "files-end" {
			return files, nil
		}
		if size, tooLarge := strings.CutPrefix(line, "too-large "); tooLarge {
			return nil, unavailable("the lease files hold %s bytes, more than the %d the operator reads", size, MaxBytes)
		}
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != "file" {
			return nil, changed("unexpected line between files")
		}
		n, err := strconv.Atoi(f[2])
		if err != nil || n < 0 || n > len(r.rest)-1 || r.rest[n] != '\n' {
			return nil, changed("a file is shorter than it was listed")
		}
		if _, dup := files[f[1]]; dup {
			return nil, changed("a file was printed twice")
		}
		files[f[1]] = r.rest[:n]
		r.rest = r.rest[n+1:]
	}
}

// replay applies the rows of one file in order, as LeaseFileLoader::load
// does: a row with a lifetime of 0 removes the address, any other row
// replaces what the address had.
func (s *Snapshot) replay(name string, data []byte) error {
	// Kea writes the header when it creates a file and ends every row with a
	// newline. A file without a header has just been created; one that does
	// not end with a newline was read while a row was being appended, or was
	// cut off when a server stopped. The unfinished row may be the renewal
	// or the removal of a lease, so nothing is concluded from the rest: the
	// files are read again at the next reconcile.
	if len(data) == 0 {
		return unavailable("lease file %s is empty: the server has not written its header yet", name)
	}
	lines := strings.Split(string(data), "\n")
	if lines[len(lines)-1] != "" {
		return unavailable("lease file %s ends in the middle of a row: the server was writing it, or stopped while it did", name)
	}
	lines = lines[:len(lines)-1]
	col := map[string]int{}
	header := strings.Split(lines[0], ",")
	for i, c := range header {
		col[c] = i
	}
	for _, c := range required {
		if _, ok := col[c]; !ok {
			return unavailable("lease file %s has no column %s: it is not a DHCPv4 lease file of a Kea version the operator reads", name, c)
		}
	}
	for n, line := range lines[1:] {
		bad := func(why string) error {
			return unavailable("row %d of lease file %s cannot be read (%s)", n+2, name, why)
		}
		f := strings.Split(line, ",")
		if len(f) != len(header) {
			return bad(fmt.Sprintf("%d fields, the header has %d", len(f), len(header)))
		}
		addr, err := netip.ParseAddr(f[col["address"]])
		if err != nil || !addr.Is4() {
			return bad("address")
		}
		valid, err := strconv.ParseUint(f[col["valid_lifetime"]], 10, 32)
		if err != nil {
			return bad("valid_lifetime")
		}
		// A time: seconds since the epoch, which a signed clock can hold.
		expire, err := strconv.ParseUint(f[col["expire"]], 10, 63)
		if err != nil {
			return bad("expire")
		}
		subnet, err := strconv.ParseUint(f[col["subnet_id"]], 10, 32)
		if err != nil {
			return bad("subnet_id")
		}
		state, err := strconv.ParseUint(f[col["state"]], 10, 32)
		if err != nil {
			return bad("state")
		}
		s.Rows++
		key := addr.String()
		if valid == 0 {
			delete(s.Leases, key)
			continue
		}
		s.Leases[key] = Lease{Address: key, HWAddr: strings.ToLower(f[col["hwaddr"]]), ClientID: strings.ToLower(f[col["client_id"]]),
			ValidLifetime: uint32(valid), Expire: expire, SubnetID: uint32(subnet), State: uint32(state)}
	}
	return nil
}

// kept reports whether a lease is one a rolling update must not lose at
// time now: an address a client holds, or one a client declined, that has
// not expired. Leases Kea has already reclaimed or released are history.
func (l Lease) kept(now int64) bool {
	return (l.State == StateDefault || l.State == StateDeclined) && int64(l.Expire) > now
}

// Kept returns how many leases of the snapshot a rolling update must not
// lose.
func (s *Snapshot) Kept() int {
	n := 0
	for _, l := range s.Leases {
		if l.kept(s.Now) {
			n++
		}
	}
	return n
}

// MissingFrom returns the addresses of the leases of s that a rolling update
// must not lose and that holder does not hold, and of how many leases they
// are. The two servers' clocks may differ, and the client's lease runs until
// the later of the two says it is over: a lease of s counts until it has
// expired by both clocks. Holder holds it when it records the address for
// the same client, in the same state and subnet, with an expiry at least as
// late, and the record has not expired by holder's own clock, by which
// holder decides whether to give the address to someone else. expired is how
// many of the missing leases holder records but takes for over.
//
// Read s before holder: a lease renewed between the two readings then shows
// with a later expiry in holder, which is fine, while the other order would
// report it missing.
func (s *Snapshot) MissingFrom(holder *Snapshot) (missing []string, expired, of int) {
	var addrs []netip.Addr
	for _, l := range s.Leases {
		if !l.kept(min(s.Now, holder.Now)) {
			continue
		}
		of++
		h, ok := holder.Leases[l.Address]
		same := ok && h.HWAddr == l.HWAddr && h.ClientID == l.ClientID && h.State == l.State && h.SubnetID == l.SubnetID && h.Expire >= l.Expire
		if same && h.kept(holder.Now) {
			continue
		}
		if same {
			expired++
		}
		addrs = append(addrs, netip.MustParseAddr(l.Address))
	}
	if len(addrs) == 0 {
		return nil, 0, of
	}
	sort.Slice(addrs, func(i, j int) bool { return addrs[i].Less(addrs[j]) })
	missing = make([]string, len(addrs))
	for i, a := range addrs {
		missing[i] = a.String()
	}
	return missing, expired, of
}

// NewestShared returns the lease a client obtained or renewed last among
// those that both snapshots record identically and that neither server has
// let expire by its own clock, and false when there is none. Such a record
// reached both servers: one of them served the client and told the other,
// or one fetched it from the other. A lease that has expired on either
// server is history there, not a lease the two hold in common.
func (s *Snapshot) NewestShared(other *Snapshot) (Lease, bool) {
	var newest Lease
	found := false
	for _, l := range s.Leases {
		if l.State != StateDefault || !l.kept(s.Now) {
			continue
		}
		o, ok := other.Leases[l.Address]
		if !ok || o != l || !o.kept(other.Now) {
			continue
		}
		if !found || l.CLTT() > newest.CLTT() || (l.CLTT() == newest.CLTT() && l.Address < newest.Address) {
			newest, found = l, true
		}
	}
	return newest, found
}
