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

// Package leasefiletest builds lease files and the output of
// leasefile.InspectCommand for tests.
package leasefiletest

import (
	"fmt"
	"sort"
	"strings"
)

// Header is the header row of a Kea 3.0 DHCPv4 lease file.
const Header = "address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id"

// Names of the files of a server, as InspectCommand prints them.
const (
	Current   = "current"
	Copy      = ".1"
	Previous  = ".2"
	Completed = ".completed"
)

// Row is a lease row: the address, the last byte of the client's hardware
// address, the lifetime and the expiry.
func Row(address string, client int, valid uint32, expire int64) string {
	return fmt.Sprintf("%s,02:00:00:00:00:%02x,,%d,%d,1,0,0,,0,,0", address, client, valid, expire)
}

// File is a lease file with the given rows.
func File(rows ...string) string {
	return strings.Join(append([]string{Header}, rows...), "\n") + "\n"
}

// Listing is one of the two file lists of the output: name to "inode size
// mtime".
type Listing map[string]string

// ListingOf lists files as they are, each with its own inode.
func ListingOf(files map[string]string) Listing {
	l := Listing{}
	for name, content := range files {
		l[name] = fmt.Sprintf("%d %d 1798550000", 100+len(name), len(content))
	}
	return l
}

func (l Listing) String() string {
	names := make([]string, 0, len(l))
	for name := range l {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "entry %s %s\n", name, l[name])
	}
	b.WriteString("end\n")
	return b.String()
}

// Output is what InspectCommand prints for files that do not change while
// they are read.
func Output(now int64, files map[string]string) []byte {
	l := ListingOf(files)
	return OutputWith(now, l, files, l)
}

// OutputWith is what InspectCommand prints when it listed before, read files
// and listed after.
func OutputWith(now int64, before Listing, files map[string]string, after Listing) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "kea-lease-files 1\n%s", before)
	for _, name := range []string{Completed, Previous, Copy, Current} {
		if content, ok := files[name]; ok {
			fmt.Fprintf(&b, "file %s %d\n%s\n", name, len(content), content)
		}
	}
	fmt.Fprintf(&b, "files-end\n%snow %d\n", after, now)
	return []byte(b.String())
}
