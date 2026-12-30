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

package leasefile

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	lt "github.com/openshift/ocp-kea-dhcp/internal/leasefile/leasefiletest"
)

const (
	now    = int64(1798550000)
	hour   = 3600
	addrA  = "10.0.0.10"
	addrB  = "10.0.0.11"
	addrC  = "10.0.0.12"
	later  = now + hour
	sooner = now + 60
	past   = now - 60

	siteFile      = "/var/lib/kea/site-a.csv"
	notInOnePiece = "one piece"
	elsewhere     = "not in /var/lib/kea"
	notJSON       = "plain JSON"
	noClock       = "no clock reading"
	midRow        = "lease file current ends in the middle of a row"
)

const defaultFile = "/var/lib/kea/kea-leases4.csv"

// held returns the addresses a snapshot holds with their expiry.
func held(s *Snapshot) map[string]int64 {
	out := map[string]int64{}
	for a, l := range s.Leases {
		out[a] = int64(l.Expire)
	}
	return out
}

func parse(t *testing.T, files map[string]string) *Snapshot {
	t.Helper()
	s, err := Parse(lt.Output(now, files))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return s
}

// The files are a journal, replayed in Kea's order: the number of rows says
// nothing, the last row of an address does.
func TestParseReplaysTheJournal(t *testing.T) {
	deleted := lt.Row(addrB, 2, 0, past)
	for name, tc := range map[string]struct {
		files map[string]string
		want  map[string]int64
		rows  int
	}{
		"one row per lease": {
			files: map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, later), lt.Row(addrB, 2, hour, later))},
			want:  map[string]int64{addrA: later, addrB: later}, rows: 2,
		},
		"a renewal replaces the earlier row": {
			files: map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, sooner), lt.Row(addrA, 1, hour, later))},
			want:  map[string]int64{addrA: later}, rows: 2,
		},
		"a row with lifetime 0 deletes the lease": {
			files: map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, later), lt.Row(addrB, 2, hour, later), deleted)},
			want:  map[string]int64{addrA: later}, rows: 3,
		},
		"deleting an address that has no lease does nothing": {
			files: map[string]string{lt.Current: lt.File(deleted, lt.Row(addrA, 1, hour, later))},
			want:  map[string]int64{addrA: later}, rows: 2,
		},
		"a lease handed out again after its deletion": {
			files: map[string]string{lt.Current: lt.File(lt.Row(addrB, 2, hour, sooner), deleted, lt.Row(addrB, 3, hour, later))},
			want:  map[string]int64{addrB: later}, rows: 3,
		},
		"many rows, few leases": {
			files: map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, sooner), lt.Row(addrA, 1, hour, sooner+1),
				lt.Row(addrA, 1, hour, sooner+2), lt.Row(addrB, 2, hour, later), deleted, lt.Row(addrA, 1, hour, later))},
			want: map[string]int64{addrA: later}, rows: 6,
		},
		"a history of cleanups: the previous result, then the journal": {
			files: map[string]string{
				lt.Previous: lt.File(lt.Row(addrA, 1, hour, sooner), lt.Row(addrB, 2, hour, sooner)),
				lt.Current:  lt.File(lt.Row(addrA, 1, hour, later), deleted, lt.Row(addrC, 3, hour, later)),
			},
			want: map[string]int64{addrA: later, addrC: later}, rows: 5,
		},
		"a cleanup running: previous result, journal set aside, new journal": {
			files: map[string]string{
				lt.Previous: lt.File(lt.Row(addrA, 1, hour, sooner), lt.Row(addrB, 2, hour, sooner)),
				lt.Copy:     lt.File(deleted, lt.Row(addrC, 3, hour, sooner)),
				lt.Current:  lt.File(lt.Row(addrC, 3, hour, later)),
			},
			want: map[string]int64{addrA: sooner, addrC: later}, rows: 5,
		},
		"a cleanup finished and not yet tidied: its result replaces the files it read": {
			files: map[string]string{
				lt.Previous:  lt.File(lt.Row(addrA, 1, hour, sooner), lt.Row(addrB, 2, hour, sooner)),
				lt.Copy:      lt.File(deleted, lt.Row(addrC, 3, hour, sooner)),
				lt.Completed: lt.File(lt.Row(addrA, 1, hour, sooner), lt.Row(addrC, 3, hour, sooner)),
				lt.Current:   lt.File(lt.Row(addrC, 3, hour, later)),
			},
			want: map[string]int64{addrA: sooner, addrC: later}, rows: 3,
		},
		"a journal with only its header": {
			files: map[string]string{lt.Current: lt.File()},
			want:  map[string]int64{}, rows: 0,
		},
		"a lease file of an earlier schema without pool_id": {
			files: map[string]string{lt.Current: "address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context\n" +
				"10.0.0.10,02:00:00:00:00:01,,3600," + fmt.Sprint(later) + ",1,0,0,,0,\n"},
			want: map[string]int64{addrA: later}, rows: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := parse(t, tc.files)
			if got := held(s); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("leases %v, want %v", got, tc.want)
			}
			if s.Rows != tc.rows || s.Now != now {
				t.Errorf("rows %d at %d, want %d at %d", s.Rows, s.Now, tc.rows, now)
			}
		})
	}
}

func TestParseReportsAnUnfinishedCleanup(t *testing.T) {
	plain := parse(t, map[string]string{lt.Previous: lt.File(), lt.Current: lt.File()})
	running := parse(t, map[string]string{lt.Previous: lt.File(), lt.Copy: lt.File(), lt.Current: lt.File()})
	if plain.Cleanup || !running.Cleanup {
		t.Errorf("cleanup: at rest %t, running %t", plain.Cleanup, running.Cleanup)
	}
}

// Anything that is not a complete, unchanged set of readable files is no
// evidence.
func TestParseFailsClosed(t *testing.T) {
	good := map[string]string{
		lt.Previous: lt.File(lt.Row(addrA, 1, hour, later)),
		lt.Current:  lt.File(lt.Row(addrB, 2, hour, later)),
	}
	listing := func(edit func(l lt.Listing)) lt.Listing {
		l := lt.ListingOf(good)
		edit(l)
		return l
	}
	output := string(lt.Output(now, good))
	for name, tc := range map[string]struct {
		out  []byte
		want string
	}{
		"nothing printed":                {out: nil, want: "could not be listed"},
		"another program's output":       {out: []byte("sh: stat: not found\n"), want: "could not be listed"},
		"no clock":                       {out: []byte(strings.Replace(output, "now ", "now x", 1)), want: noClock},
		"cut short in a file":            {out: []byte(output[:len(output)-150]), want: notInOnePiece},
		"cut short before the list":      {out: []byte(output[:strings.Index(output, "files-end")]), want: notInOnePiece},
		"second list missing":            {out: []byte(output[:strings.Index(output, "files-end")+len("files-end\n")]), want: "incomplete file list"},
		"no clock after the second list": {out: []byte(output[:strings.LastIndex(output, "now ")]), want: noClock},
		"the clock cut short":            {out: []byte(strings.TrimSuffix(output, "\n")), want: noClock},
		"text after the clock":           {out: []byte(output + "x\n"), want: noClock},
		"a file shorter than listed":     {out: []byte(strings.Replace(output, lt.Row(addrA, 1, hour, later)+"\n", "", 1)), want: "shorter than it was listed"},
		"a cleanup set the journal aside while it was read": {
			out:  lt.OutputWith(now, lt.ListingOf(good), good, listing(func(l lt.Listing) { l[lt.Copy] = "7 10 1" })),
			want: "file .1 changed",
		},
		"a cleanup replaced its previous result while it was read": {
			out:  lt.OutputWith(now, lt.ListingOf(good), good, listing(func(l lt.Listing) { l[lt.Previous] = "999 " + fmt.Sprint(len(good[lt.Previous])) + " 1798550000" })),
			want: "file .2 changed",
		},
		"a cleanup removed a file while it was read": {
			out:  lt.OutputWith(now, lt.ListingOf(good), good, listing(func(l lt.Listing) { delete(l, lt.Previous) })),
			want: "file .2 changed",
		},
		"a finished cleanup appeared while the files were read": {
			out:  lt.OutputWith(now, lt.ListingOf(good), good, listing(func(l lt.Listing) { l[lt.Completed] = "8 10 1" })),
			want: "file .completed changed",
		},
		"the journal was rotated while it was read": {
			out:  lt.OutputWith(now, lt.ListingOf(good), good, listing(func(l lt.Listing) { l[lt.Current] = "555 111 1798550001" })),
			want: "rotated",
		},
		"the journal is gone afterwards": {
			out:  lt.OutputWith(now, lt.ListingOf(good), good, listing(func(l lt.Listing) { delete(l, lt.Current) })),
			want: "rotated",
		},
		"a listed file was not printed": {
			out:  lt.OutputWith(now, lt.ListingOf(good), map[string]string{lt.Current: good[lt.Current]}, lt.ListingOf(good)),
			want: "file .2 disappeared",
		},
		"no lease file": {
			out:  lt.Output(now, map[string]string{}),
			want: "no lease file",
		},
		"too large": {
			out:  []byte("kea-lease-files 1\n" + lt.ListingOf(good).String() + "too-large 99999999\n"),
			want: "99999999 bytes",
		},
		"a row with too few fields": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, later), "10.0.0.11,02:00:00:00:00:02")}),
			want: "row 3 of lease file current",
		},
		"a row whose address is not one": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.File(lt.Row("10.0.0.300", 1, hour, later))}),
			want: "row 2 of lease file current cannot be read (address)",
		},
		"an IPv6 lease file": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.File(lt.Row("2001:db8::1", 1, hour, later))}),
			want: "(address)",
		},
		"a row whose expiry is not a number": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.File(strings.Replace(lt.Row(addrA, 1, hour, later), fmt.Sprint(later), "soon", 1))}),
			want: "(expire)",
		},
		"a row whose expiry is no time a clock can show": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.File(strings.Replace(lt.Row(addrA, 1, hour, later), fmt.Sprint(later), "18446744073709551615", 1))}),
			want: "(expire)",
		},
		"a row whose lifetime is negative": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.File(strings.Replace(lt.Row(addrA, 1, hour, later), ",3600,", ",-1,", 1))}),
			want: "(valid_lifetime)",
		},
		"no header": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.Row(addrA, 1, hour, later) + "\n"}),
			want: "has no column address",
		},
		"a header without the state column": {
			out:  lt.Output(now, map[string]string{lt.Current: "address,hwaddr,client_id,valid_lifetime,expire,subnet_id\n"}),
			want: "has no column state",
		},
		// A row that is not finished is not skipped: it may be the renewal or
		// the removal of a lease, and the rows before it would then say
		// something that is no longer so.
		"the journal ends in the middle of a row": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, later)) + "10.0.0.11,02:00:00"}),
			want: midRow,
		},
		"the unfinished last row removes a lease the rows before it give": {
			out: lt.Output(now, map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, later), lt.Row(addrB, 2, hour, later)) +
				strings.TrimSuffix(lt.Row(addrB, 2, 0, past), ",0")}),
			want: midRow,
		},
		"the last row is complete but for its newline": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, later)) + lt.Row(addrB, 2, hour, later)}),
			want: midRow,
		},
		"a journal whose header is not finished": {
			out:  lt.Output(now, map[string]string{lt.Current: lt.Header[:20]}),
			want: midRow,
		},
		"a journal Kea has just created, without its header": {
			out:  lt.Output(now, map[string]string{lt.Previous: lt.File(lt.Row(addrA, 1, hour, later)), lt.Current: ""}),
			want: "lease file current is empty",
		},
		"an empty file among those Kea only reads": {
			out:  lt.Output(now, map[string]string{lt.Copy: "", lt.Current: lt.File(lt.Row(addrA, 1, hour, later))}),
			want: "lease file .1 is empty",
		},
		"a file Kea only reads that ends in the middle of a row": {
			out: lt.Output(now, map[string]string{lt.Previous: lt.File(lt.Row(addrA, 1, hour, later)) + "10.0.0.11,02",
				lt.Current: lt.File()}),
			want: "lease file .2 ends in the middle of a row",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := Parse(tc.out)
			var u *Unavailable
			if s != nil || !errors.As(err, &u) {
				t.Fatalf("Parse returned %+v, %v; want no snapshot and an *Unavailable", s, err)
			}
			if !strings.Contains(u.Reason, tc.want) {
				t.Errorf("reason %q does not say %q", u.Reason, tc.want)
			}
			if u.Settled {
				t.Errorf("%q is reported as settled: looking again can succeed", u.Reason)
			}
		})
	}
}

// A journal that grew while it was read is the normal case of a server that
// keeps serving.
func TestParseAcceptsAJournalThatGrew(t *testing.T) {
	files := map[string]string{lt.Current: lt.File(lt.Row(addrA, 1, hour, later))}
	after := lt.ListingOf(files)
	after[lt.Current] = strings.Replace(after[lt.Current], fmt.Sprint(len(files[lt.Current])), "9999", 1)
	s, err := Parse(lt.OutputWith(now, lt.ListingOf(files), files, after))
	if err != nil || len(s.Leases) != 1 {
		t.Fatalf("Parse: %+v, %v", s, err)
	}
}

func snapshot(at int64, leases ...Lease) *Snapshot {
	s := &Snapshot{Now: at, Leases: map[string]Lease{}}
	for _, l := range leases {
		s.Leases[l.Address] = l
	}
	return s
}

func lease(address string, client int, expire int64) Lease {
	return Lease{Address: address, HWAddr: fmt.Sprintf("02:00:00:00:00:%02x", client), ValidLifetime: hour, Expire: uint64(expire), SubnetID: 1}
}

func with(l Lease, edit func(*Lease)) Lease {
	edit(&l)
	return l
}

// What a holder must have of another server's leases, record by record.
func TestMissingFrom(t *testing.T) {
	a, b, c := lease(addrA, 1, later), lease(addrB, 2, later), lease(addrC, 3, later)
	// A lease with 30 seconds left by a clock that reads now.
	ending := lease(addrA, 1, now+30)
	declined := func(l Lease) Lease { return with(l, func(l *Lease) { l.State = StateDeclined }) }
	for name, tc := range map[string]struct {
		leaving, holder *Snapshot
		want            []string
		// expired: how many of them the holder records, but as over.
		expired int
		// of: how many leases had to be held.
		of int
	}{
		"the same leases":                    {snapshot(now, a, b), snapshot(now, a, b), nil, 0, 2},
		"the holder has more":                {snapshot(now, a), snapshot(now, a, b, c), nil, 0, 1},
		"nothing to lose":                    {snapshot(now), snapshot(now), nil, 0, 0},
		"the holder has nothing":             {snapshot(now, b, a), snapshot(now), []string{addrA, addrB}, 0, 2},
		"as many leases, not the same ones":  {snapshot(now, a, b), snapshot(now, a, c), []string{addrB}, 0, 2},
		"the holder has it for someone else": {snapshot(now, a), snapshot(now, lease(addrA, 9, later)), []string{addrA}, 0, 1},
		"the holder has it under another client identifier": {snapshot(now, with(a, func(l *Lease) { l.ClientID = "01:aa" })),
			snapshot(now, with(a, func(l *Lease) { l.ClientID = "01:bb" })), []string{addrA}, 0, 1},
		"the holder has an earlier renewal": {snapshot(now, a), snapshot(now, lease(addrA, 1, sooner)), []string{addrA}, 0, 1},
		"the holder has a later renewal":    {snapshot(now, lease(addrA, 1, sooner)), snapshot(now, a), nil, 0, 1},
		"the holder has it in another subnet": {snapshot(now, a),
			snapshot(now, with(a, func(l *Lease) { l.SubnetID = 2 })), []string{addrA}, 0, 1},
		"an expired lease is history":                  {snapshot(now, lease(addrA, 1, past), b), snapshot(now, b), nil, 0, 1},
		"a lease that expires this second is history":  {snapshot(now, lease(addrA, 1, now)), snapshot(now), nil, 0, 0},
		"a lease Kea reclaimed is history":             {snapshot(now, with(a, func(l *Lease) { l.State = 2 })), snapshot(now), nil, 0, 0},
		"a lease the client released is history":       {snapshot(now, with(a, func(l *Lease) { l.State = 3 })), snapshot(now), nil, 0, 0},
		"a declined address must be kept":              {snapshot(now, declined(a)), snapshot(now), []string{addrA}, 0, 1},
		"a declined address the holder has as a lease": {snapshot(now, declined(a)), snapshot(now, a), []string{addrA}, 0, 1},
		"a lease the holder has already reclaimed":     {snapshot(now, a), snapshot(now, with(a, func(l *Lease) { l.State = 2 })), []string{addrA}, 0, 1},
		"addresses in numeric order": {snapshot(now, lease("10.0.0.9", 1, later), lease("10.0.0.100", 2, later), lease("10.0.0.10", 3, later)),
			snapshot(now), []string{"10.0.0.9", "10.0.0.10", "10.0.0.100"}, 0, 3},

		// The holder must hold the lease by its own clock: a holder whose
		// clock is ahead takes a lease for over, and gives the address to
		// someone else, while the client still has it.
		"the holder's clock is ahead and the lease is over there":       {snapshot(now, ending, b), snapshot(now+50, ending, b), []string{addrA}, 1, 2},
		"the lease ends this second by the holder's clock":              {snapshot(now, ending), snapshot(now+30, ending), []string{addrA}, 1, 1},
		"the lease has a second left by the holder's clock":             {snapshot(now, ending), snapshot(now+29, ending), nil, 0, 1},
		"the holder's clock is behind":                                  {snapshot(now, ending), snapshot(now-50, ending), nil, 0, 1},
		"the holder's clock is ahead and it has a renewal that runs":    {snapshot(now, ending), snapshot(now+50, a), nil, 0, 1},
		"the holder's clock is ahead and its renewal is over there too": {snapshot(now, ending), snapshot(now+50, lease(addrA, 1, now+40)), []string{addrA}, 1, 1},
		"over by the holder's clock and for another client":             {snapshot(now, ending), snapshot(now+50, lease(addrA, 9, now+30)), []string{addrA}, 0, 1},
		"one over by the holder's clock, one not there":                 {snapshot(now, ending, b), snapshot(now+50, ending), []string{addrA, addrB}, 1, 2},
		"a declined address that is over by the holder's clock":         {snapshot(now, declined(ending)), snapshot(now+50, declined(ending)), []string{addrA}, 1, 1},

		// A lease counts until both clocks say it is over: the clock of the
		// server that leaves may be the one that is ahead.
		"over by the clock of the server that leaves, which is ahead; the holder has it": {snapshot(now+50, ending), snapshot(now, ending), nil, 0, 1},
		"over by the clock of the server that leaves, which is ahead; the holder has not": {snapshot(now+50, ending, b), snapshot(now, b),
			[]string{addrA}, 0, 2},
		"over by the clock of the server that leaves; the holder has it for someone else": {snapshot(now+50, ending), snapshot(now, lease(addrA, 9, now+30)),
			[]string{addrA}, 0, 1},
		"over by the holder's clock, which is ahead; the holder has not": {snapshot(now-120, lease(addrA, 1, past)), snapshot(now), []string{addrA}, 0, 1},
		"over by both clocks, the holder has it":                         {snapshot(now+50, ending), snapshot(now+40, ending), nil, 0, 0},
		"over by both clocks, the holder has not":                        {snapshot(now+50, ending), snapshot(now+31, b), nil, 0, 0},
		"ends this second by the earlier clock, the holder has not":      {snapshot(now+50, ending), snapshot(now + 30), nil, 0, 0},
		"has a second left by the earlier clock, the holder has not":     {snapshot(now+50, ending), snapshot(now + 29), []string{addrA}, 0, 1},
		"a declined address over by the clock of the server that leaves": {snapshot(now+50, declined(ending)), snapshot(now), []string{addrA}, 0, 1},
		"a reclaimed lease is history whatever the clocks say":           {snapshot(now+50, with(ending, func(l *Lease) { l.State = 2 })), snapshot(now), nil, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got, expired, of := tc.leaving.MissingFrom(tc.holder)
			if !reflect.DeepEqual(got, tc.want) || expired != tc.expired || of != tc.of {
				t.Errorf("missing %v, %d of them expired, of %d; want %v, %d, of %d", got, expired, of, tc.want, tc.expired, tc.of)
			}
		})
	}
}

func TestKept(t *testing.T) {
	s := snapshot(now, lease(addrA, 1, later), lease(addrB, 2, past), with(lease(addrC, 3, later), func(l *Lease) { l.State = 2 }),
		with(lease("10.0.0.13", 4, later), func(l *Lease) { l.State = StateDeclined }))
	if got := s.Kept(); got != 2 {
		t.Errorf("Kept() = %d, want 2", got)
	}
}

func TestNewestShared(t *testing.T) {
	a, b := lease(addrA, 1, later), lease(addrB, 2, later+30)
	// Obtained five minutes ago for ten minutes, and one that ended a
	// minute ago.
	short := with(lease(addrC, 3, now+300), func(l *Lease) { l.ValidLifetime = 600 })
	over := with(lease(addrC, 3, past), func(l *Lease) { l.ValidLifetime = 300 })
	for name, tc := range map[string]struct {
		one, other *Snapshot
		// want is the address of the lease found, "" for none.
		want string
		cltt int64
	}{
		"nothing in common":     {snapshot(now, a), snapshot(now, b), "", 0},
		"no leases":             {snapshot(now), snapshot(now), "", 0},
		"the newest of several": {snapshot(now, a, b), snapshot(now, a, b), addrB, later + 30 - hour},
		"a record that differs in its expiry is not shared": {snapshot(now, a, b), snapshot(now, a, lease(addrB, 2, later+31)), addrA, later - hour},
		"a record for another client is not shared":         {snapshot(now, a), snapshot(now, lease(addrA, 2, later)), "", 0},
		"a declined address is no client's transaction": {snapshot(now, with(a, func(l *Lease) { l.State = StateDeclined })),
			snapshot(now, with(a, func(l *Lease) { l.State = StateDeclined })), "", 0},

		// A lease that is over on either server is not one they hold.
		"the only common lease ended a minute ago":           {snapshot(now, over), snapshot(now, over), "", 0},
		"the newest common lease ended, an older one runs":   {snapshot(now, over, a), snapshot(now, over, a), addrA, later - hour},
		"a lease that ends this second":                      {snapshot(now, lease(addrA, 1, now)), snapshot(now, lease(addrA, 1, now)), "", 0},
		"a lease with a second left":                         {snapshot(now, lease(addrA, 1, now+1)), snapshot(now, lease(addrA, 1, now+1)), addrA, now + 1 - hour},
		"over by the other server's clock only":              {snapshot(now, short), snapshot(now+300, short), "", 0},
		"over by this server's clock only":                   {snapshot(now+300, short), snapshot(now, short), "", 0},
		"running by both clocks, which differ":               {snapshot(now+299, short), snapshot(now-50, short), addrC, now - 300},
		"a lease the servers reclaimed is not one they hold": {snapshot(now, with(a, func(l *Lease) { l.State = 2 })), snapshot(now, with(a, func(l *Lease) { l.State = 2 })), "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			for _, pair := range [][2]*Snapshot{{tc.one, tc.other}, {tc.other, tc.one}} {
				got, found := pair[0].NewestShared(pair[1])
				if found != (tc.want != "") || got.Address != tc.want || (found && got.CLTT() != tc.cltt) {
					t.Errorf("NewestShared() = %+v (obtained %d), %t; want %q obtained %d", got, got.CLTT(), found, tc.want, tc.cltt)
				}
			}
		})
	}
}

func TestLocation(t *testing.T) {
	for name, tc := range map[string]struct {
		config  string
		want    string
		reason  string
		settled bool
	}{
		"no lease database: Kea's default": {config: `{"Dhcp4":{}}`, want: defaultFile},
		"memfile without a name":           {config: `{"Dhcp4":{"lease-database":{"type":"memfile","lfc-interval":60}}}`, want: defaultFile},
		"persist true":                     {config: `{"Dhcp4":{"lease-database":{"type":"memfile","persist":true}}}`, want: defaultFile},
		"a name of its own":                {config: `{"Dhcp4":{"lease-database":{"type":"memfile","name":"site-a.csv"}}}`, want: siteFile},
		"a path in the data directory":     {config: `{"Dhcp4":{"lease-database":{"name":"/var/lib/kea/site-a.csv"}}}`, want: siteFile},
		"a path that is not clean":         {config: `{"Dhcp4":{"lease-database":{"name":"/var/lib/kea/./x/../site-a.csv"}}}`, want: siteFile},
		"lease checks that only warn":      {config: `{"Dhcp4":{"sanity-checks":{"lease-checks":"warn"}}}`, want: defaultFile},
		"persistence turned off":           {config: `{"Dhcp4":{"lease-database":{"type":"memfile","persist":false}}}`, reason: "persist is false", settled: true},
		"a path elsewhere":                 {config: `{"Dhcp4":{"lease-database":{"name":"/tmp/leases.csv"}}}`, reason: elsewhere, settled: true},
		"a path that climbs out":           {config: `{"Dhcp4":{"lease-database":{"name":"/var/lib/kea/../../etc/passwd"}}}`, reason: elsewhere, settled: true},
		"a relative path with a directory": {config: `{"Dhcp4":{"lease-database":{"name":"sub/leases.csv"}}}`, reason: elsewhere, settled: true},
		"a name with shell characters":     {config: `{"Dhcp4":{"lease-database":{"name":"a;rm -rf x.csv"}}}`, reason: "characters", settled: true},
		"a name that starts with a dash":   {config: `{"Dhcp4":{"lease-database":{"name":"-n"}}}`, reason: "characters", settled: true},
		"a database server":                {config: `{"Dhcp4":{"lease-database":{"type":"mysql","name":"kea"}}}`, reason: "mysql, not a memfile", settled: true},
		"lease checks that delete":         {config: `{"Dhcp4":{"sanity-checks":{"lease-checks":"del"}}}`, reason: "lease-checks", settled: true},
		"not JSON":                         {config: `{"Dhcp4": { # comment`, reason: notJSON},
		"cut short":                        {config: `{"Dhcp4":{"lease-database":{"type":"memf`, reason: notJSON},
		"another daemon's configuration":   {config: `{"Dhcp6":{}}`, reason: notJSON},
		"empty":                            {config: ``, reason: notJSON},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Location([]byte(tc.config))
			if tc.reason == "" {
				if err != nil || got != tc.want {
					t.Fatalf("Location() = %q, %v; want %q", got, err, tc.want)
				}
				return
			}
			var u *Unavailable
			if got != "" || !errors.As(err, &u) || !strings.Contains(u.Reason, tc.reason) || u.Settled != tc.settled {
				t.Fatalf("Location() = %q, %v; want an *Unavailable saying %q, settled %t", got, err, tc.reason, tc.settled)
			}
		})
	}
}

// The path is an argument of the script, never part of it.
func TestInspectCommandPassesThePathAsAnArgument(t *testing.T) {
	cmd := InspectCommand(defaultFile)
	if len(cmd) != 5 || cmd[0] != "sh" || cmd[1] != "-c" || cmd[4] != defaultFile {
		t.Fatalf("command %q", cmd)
	}
	if strings.Contains(cmd[2], "kea-leases4") || strings.Contains(cmd[2], "/var/lib") {
		t.Errorf("the script names a path:\n%s", cmd[2])
	}
	if !reflect.DeepEqual(InspectCommand("/var/lib/kea/other.csv")[:4], cmd[:4]) {
		t.Error("the script depends on the path")
	}
}
