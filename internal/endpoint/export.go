package endpoint

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// File export (NFS). Export state lives in the dataset's sharenfs and
// nowhere else (ADR 0004): a local value in the canonical grammar
// (ParseShareNFS) is the volume's client list, and is the only form ever
// written. Any other local value, or a received one, is someone else's:
// served untouched, never written. Publish and Unpublish change one client
// at a time under the volume's lock, so concurrent front ends cannot drop
// each other's clients.
//
// `zfs set sharenfs=...` exits 0 even when the export fails (libzfs discards
// the exportfs status), so the kernel's export table (/var/lib/nfs/etab) is
// a planner input and is re-read after every change, and Publish also
// requires running nfsd threads.

// NFSClient is one client network allowed to mount a volume.
type NFSClient struct {
	// Host is a masked IPv4 CIDR that always carries its prefix length,
	// "/32" for a single address: "10.0.0.5/32", "10.20.0.0/24".
	//
	// Why no hostnames: nfs-utils resolves a name on every `exportfs -ra`
	// (any sharenfs change on any dataset, `zfs share -a` at boot, an
	// nfs-server reload). When DNS or NSS fails at that moment it logs
	// "Failed to resolve" and drops the client from etab, still exiting 0,
	// and nothing re-adds it: the node silently loses access. It also
	// writes a name or bare address under the canonical name of the first
	// client with the same address, so etab cannot be checked against what
	// was asked (support/export/client.c client_lookup).
	//
	// Why always "/N": nfs-utils classes a client containing '/' as a
	// subnet (MCL_SUBNETWORK). It keeps that string verbatim, never
	// resolves it and never merges it with other clients, so etab shows
	// exactly the string written to sharenfs.
	Host     string
	ReadOnly bool
	// unknownMode marks an etab line whose options start with neither ro
	// nor rw. It serves no request, so verification fails closed.
	unknownMode bool
	// broad marks an etab line with an option our sharenfs never yields
	// and that widens access (no_root_squash, insecure, crossmnt, a
	// flavor other than sys, anonuid other than 65534, ...), a token it
	// does not know, or a per-flavor mode that differs from the leading
	// one (the kernel enforces the flavor's). It serves no request.
	broad bool
	// crossmnt: the line exports the mounts below its path too
	// (nfs-utils cache.c path_matches, lookup_export).
	crossmnt bool
	// dormant marks a line after one mountd's export_read stops at
	// (exports.c:116 exp[512], nfslib.h:85 e_path, the '-' client at
	// exports.c:150-161, export.c:122): mountd does not serve it now, but
	// the grant stays configured and returns once that line goes, so it
	// counts as a grant, not as served.
	dormant bool
}

func (c NFSClient) mode() string {
	if c.ReadOnly {
		return "ro"
	}
	return "rw"
}

// prefix is the client's network, normalized (masked). Clients compare by
// it, never by spelling. An etab host that is not a subnet (a name, or a
// bare address, which nfs-utils resolves and may rename) has none.
func (c NFSClient) prefix() (netip.Prefix, bool) {
	if !strings.Contains(c.Host, "/") {
		return netip.Prefix{}, false
	}
	p, err := netip.ParsePrefix(c.Host)
	if err != nil {
		return netip.Prefix{}, false
	}
	return p.Masked(), true
}

// maxPropLen is ZFS_MAXPROPLEN (ZAP_MAXVALUELEN, 8192) minus the
// terminating NUL: libzfs refuses a value with strlen >= ZFS_MAXPROPLEN
// (libzfs_util.c zprop_parse_value), for sharenfs and user properties alike.
const maxPropLen = 8191

// DefaultNFSMinPrefix is the broadest client network Publish accepts by
// default: an IPv4 /16.
const DefaultNFSMinPrefix = 16

// ParseClient validates and normalizes a client spec: an IPv4 address
// (stored as a /32) or an IPv4 CIDR with its host bits zero. Hostnames,
// IPv6, wildcards, netgroups, inet_aton spellings (hex, octal, short forms)
// and /0 are refused. Only digits, '.' and '/' can come out, so none of
// sharenfs' separators (',' ':' '=') or exportfs' syntax ('(' '*' '@'
// space) can reach the property. The configured floor on the prefix length
// is Publish's (Config.NFSMinPrefix), not this function's.
func ParseClient(host string, readOnly bool) (NFSClient, error) {
	p, err := parseClient(host)
	if err != nil {
		return NFSClient{}, err
	}
	return NFSClient{Host: p.String(), ReadOnly: readOnly}, nil
}

func parseClient(host string) (netip.Prefix, error) {
	bad := func(why string) error {
		return errorf(InvalidArgument, "invalid NFS client %q: %s", host, why)
	}
	const want = "want an IPv4 address or IPv4 CIDR (hostnames are not accepted: nfs-utils drops a name it cannot resolve on any later exportfs)"
	if len(host) > len("255.255.255.255/32") {
		return netip.Prefix{}, bad(want)
	}
	var p netip.Prefix
	if strings.Contains(host, "/") {
		var err error
		if p, err = netip.ParsePrefix(host); err != nil || !p.Addr().Is4() || p.String() != host {
			return netip.Prefix{}, bad(want)
		}
		if p.Masked() != p {
			return netip.Prefix{}, bad(fmt.Sprintf("host bits are set; the network is %s", p.Masked()))
		}
	} else {
		a, err := netip.ParseAddr(host)
		if err != nil || !a.Is4() || a.String() != host {
			return netip.Prefix{}, bad(want)
		}
		p = netip.PrefixFrom(a, 32)
	}
	if p.Bits() == 0 {
		return netip.Prefix{}, bad("/0 exports to every host")
	}
	return p, nil
}

// checkFloor refuses a client network broader than /min.
func checkFloor(c NFSClient, min int) error {
	if p, ok := c.prefix(); !ok || p.Bits() < min {
		return errorf(InvalidArgument, "NFS client %s is broader than the configured minimum prefix /%d", c.Host, min)
	}
	return nil
}

// compareClients is a total order: by network address, then prefix
// length, then mode. Hosts that are not networks (never ours) sort after,
// by spelling.
func compareClients(a, b NFSClient) int {
	pa, oka := a.prefix()
	pb, okb := b.prefix()
	switch {
	case oka && okb:
		if c := pa.Addr().Compare(pb.Addr()); c != 0 {
			return c
		}
		if c := cmp.Compare(pa.Bits(), pb.Bits()); c != 0 {
			return c
		}
	case oka != okb:
		if oka {
			return -1
		}
		return 1
	default:
		if c := strings.Compare(a.Host, b.Host); c != 0 {
			return c
		}
	}
	switch {
	case a.ReadOnly == b.ReadOnly:
		return 0
	case !a.ReadOnly:
		return -1
	}
	return 1
}

func sortClients(cs []NFSClient) []NFSClient {
	cs = slices.Clone(cs)
	slices.SortStableFunc(cs, compareClients)
	return cs
}

// overlap returns a client in cs whose network overlaps c's (contains it,
// is contained by it, or is the same), if any.
func overlap(cs []NFSClient, c NFSClient) (NFSClient, bool) {
	pc, ok := c.prefix()
	if !ok {
		return NFSClient{}, false
	}
	for _, x := range cs {
		if px, ok := x.prefix(); ok && px.Overlaps(pc) {
			return x, true
		}
	}
	return NFSClient{}, false
}

// ShareNFS is the sharenfs value for a client list: "rw=a:b,ro=c" with
// hosts sorted, or "off" for none. It is the only form ever written, so
// equality with the stored value means "already applied". No other option
// is emitted: squash and security stay at the exportfs defaults
// (root_squash, sec=sys).
func ShareNFS(cs []NFSClient) string {
	var rw, ro []string
	for _, c := range sortClients(cs) {
		if c.ReadOnly {
			ro = append(ro, c.Host)
		} else {
			rw = append(rw, c.Host)
		}
	}
	var opts []string
	if len(rw) > 0 {
		opts = append(opts, "rw="+strings.Join(rw, ":"))
	}
	if len(ro) > 0 {
		opts = append(opts, "ro="+strings.Join(ro, ":"))
	}
	if len(opts) == 0 {
		return "off"
	}
	return strings.Join(opts, ",")
}

// ParseShareNFS reads a sharenfs value in the endpoint's canonical grammar
// (ADR 0004, csi-nfs-design §2) and reports whether it is one:
//
//	canonical := "off" | rw [ "," ro ] | ro
//	rw := "rw=" list    ro := "ro=" list
//	list := cidr { ":" cidr }   (non-empty, sorted as ShareNFS sorts)
//	cidr := a masked IPv4 network always written with "/N", N >= 1
//
// and no two networks in the whole value overlap, whatever their mode. A
// value is canonical exactly when ShareNFS of its clients spells it, so
// ShareNFS(ParseShareNFS(s)) == s. Such a value carries no option and no
// name, so exportfs reads every client as a subnet, verbatim (Fact C).
//
// The configured floor (Config.NFSMinPrefix) is not part of the grammar:
// it limits what Publish and CreateVolume grant, and raising it must not
// turn an existing export into someone else's value.
func ParseShareNFS(s string) ([]NFSClient, bool) {
	if s == "off" {
		return nil, true
	}
	if s == "" || len(s) > maxPropLen {
		return nil, false
	}
	var cs []NFSClient
	for i, part := range strings.Split(s, ",") {
		mode, list, ok := strings.Cut(part, "=")
		if !ok || (mode != "rw" && mode != "ro") || (i > 0 && mode != "ro") || list == "" {
			return nil, false
		}
		for _, h := range strings.Split(list, ":") {
			if !strings.Contains(h, "/") {
				return nil, false
			}
			c, err := ParseClient(h, mode == "ro")
			if err != nil || c.Host != h {
				return nil, false
			}
			if _, bad := overlap(cs, c); bad {
				return nil, false
			}
			cs = append(cs, c)
		}
	}
	if ShareNFS(cs) != s {
		return nil, false
	}
	return sortClients(cs), true
}

// Etab is the kernel NFS server's export table: export path to the clients
// it serves, as exportfs last applied it.
type Etab map[string][]NFSClient

// ParseEtab reads /var/lib/nfs/etab: one "path<TAB>client(ro|rw,...)" line
// per client, with special characters in the path written as \ooo. A line
// whose first option is neither ro nor rw is kept with an unknown mode: it
// is served (Unpublish must not report it gone) but in no mode Publish can
// confirm. Lines keep their file order, which is mountd's order within a
// client class (nfs-utils xtab.c xtab_write, cache.c lookup_export).
//
// Every line is read, whatever its length: the file is in memory already,
// and a line cut or dropped (as bufio.Scanner's limit did, silently, to
// every line after it) would make a served export read as absent.
//
// mountd itself stops reading at the first line it cannot parse: a token
// that fills its buffer, or a '-' client (below). Those lines and every
// line after them are kept but marked dormant: mountd does not serve them,
// so serves ignores them, but they stay configured and count everywhere
// else, since the grant returns once the stopping line is gone.
func ParseEtab(b []byte) Etab {
	t := Etab{}
	stopped := false
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		path, rest, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if !mountdTokenFits(path, etabPathTokSize) || !mountdTokenFits(rest, etabClientTokSize) {
			// mountd's xgettok returns -1 for a token that fills its buffer,
			// getexportent fails, and export_read stops reading the etab
			// (exports.c:116, 940-945, xio.c xgettok, export.c:122).
			stopped = true
		}
		host, opts, ok := strings.Cut(rest, "(")
		if !ok {
			continue
		}
		if strings.HasPrefix(host, "-") {
			// mountd's getexportent reads a '-' client as default options,
			// fails on the "(", and export_read stops reading the etab
			// (exports.c:150-161, export.c:122).
			stopped = true
		}
		c := NFSClient{Host: strings.ToLower(host)}
		switch opts[:strings.IndexAny(opts+",", ",)")] {
		case "ro":
			c.ReadOnly = true
		case "rw":
		default:
			c.unknownMode = true
		}
		c.broad, c.crossmnt = etabOptions(strings.TrimSuffix(opts, ")"), c.ReadOnly)
		c.dormant = stopped
		path = unescapeOctal(path)
		t[path] = append(t[path], c)
	}
	return t
}

// Buffer sizes mountd reads the etab's tokens into: the client token
// (exports.c:116, char exp[512]) and the path (nfslib.h:85, e_path
// [NFS_MAXPATHLEN+1], passed by getpath at exports.c:940-945).
const (
	etabClientTokSize = 512
	etabPathTokSize   = 1024 + 1
)

// mountdTokenFits reports whether mountd's xgettok (nfsref exports.go, xio.c)
// reads tok, which runs to the first space or tab, into a buffer of size
// bytes. It replays xgettok: double quotes toggle and are dropped, each other
// byte is appended, and a \ooo that just completed collapses to one byte. The
// loop ends once the token is size bytes long, and a token still at size is
// refused (-1), so this is false when bytes remain or the token filled the
// buffer exactly.
func mountdTokenFits(tok string, size int) bool {
	if i := strings.IndexAny(tok, " \t"); i >= 0 {
		tok = tok[:i]
	}
	oct := func(c byte) bool { return c >= '0' && c <= '7' }
	buf := make([]byte, 0, len(tok))
	for i := 0; i < len(tok) && len(buf) < size; i++ {
		if tok[i] == '"' {
			continue
		}
		buf = append(buf, tok[i])
		n := len(buf)
		if n >= 4 && buf[n-4] == '\\' && oct(buf[n-3]) && oct(buf[n-2]) && oct(buf[n-1]) {
			if v := int(buf[n-3]-'0')*64 + int(buf[n-2]-'0')*8 + int(buf[n-1]-'0'); v < 256 {
				buf = append(buf[:n-4], byte(v))
			}
		}
	}
	return len(buf) < size
}

// etabOptions checks an etab option list against what exportfs writes for
// a line of our sharenfs (libshare "sec=sys,<mode>,no_subtree_check,
// mountpoint" with nfs-utils defaults; exports.c putexportent and
// secinfo_show). Anything else that is not known to be narrower is broad.
func etabOptions(opts string, readOnly bool) (broad, crossmnt bool) {
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	for _, o := range strings.Split(opts, ",") {
		switch {
		case o == "ro" || o == "rw":
			// the leading mode, or a flavor's: the kernel enforces the
			// flavor's flags, so every one must agree
			if o != mode {
				broad = true
			}
		case o == "crossmnt":
			crossmnt, broad = true, true
		case o == "sync", o == "async", o == "wdelay", o == "no_wdelay", o == "hide",
			o == "nocrossmnt", o == "secure", o == "root_squash", o == "all_squash",
			o == "no_all_squash", o == "subtree_check", o == "no_subtree_check",
			o == "secure_locks", o == "acl", o == "no_acl", o == "nordirplus",
			o == "security_label", o == "sign_fh", o == "pnfs", o == "no_pnfs",
			o == "mountpoint", strings.HasPrefix(o, "mountpoint="),
			o == "anonuid=65534", o == "anongid=65534",
			strings.HasPrefix(o, "fsid="), strings.HasPrefix(o, "xprtsec="):
		case strings.HasPrefix(o, "sec="):
			for _, f := range strings.Split(o[4:], ":") {
				if f != "sys" && f != "unix" {
					broad = true
				}
			}
		default:
			broad = true
		}
	}
	return broad, crossmnt
}

// etabClass is nfs-utils' client class of an etab host (client.c
// client_gettype); mountd tries fqdn, then subnet, then the rest.
func etabClass(h string) string {
	switch {
	case h == "" || h == "*":
		return "anonymous"
	case strings.HasPrefix(h, "gss/"):
		return "gss"
	case h[0] == '@':
		return "netgroup"
	}
	for i := 0; i < len(h); i++ {
		switch h[i] {
		case '*', '?', '[':
			return "wildcard"
		case '/':
			return "subnet"
		case '\\':
			i++
		}
	}
	return "fqdn"
}

// mayMatch reports whether etab client c can match an address of network
// p. A name, wildcard or netgroup, or a subnet spelling Go does not take
// (nfs-utils also takes "/024", "/+24" and dotted masks), may match any.
func (c NFSClient) mayMatch(p netip.Prefix) bool {
	switch etabClass(c.Host) {
	case "gss":
		return false
	case "subnet":
		if q, ok := c.prefix(); ok {
			return q.Overlaps(p)
		}
	case "fqdn":
		if a, err := netip.ParseAddr(c.Host); err == nil && a.Is4() && a.String() == c.Host {
			return p.Contains(a)
		}
	}
	return true
}

func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Lookup returns how path is exported to client host (an address or CIDR,
// as ParseClient takes it). Entries compare by normalized network: only an
// etab subnet entry for the same network matches. A name or bare address
// in etab never matches, and neither does a different network that merely
// contains host.
func (t Etab) Lookup(path, host string) (NFSClient, bool) {
	want, err := parseClient(host)
	if err != nil {
		return NFSClient{}, false
	}
	for _, c := range t[path] {
		if p, ok := c.prefix(); ok && p == want {
			return c, true
		}
	}
	return NFSClient{}, false
}

// serves reports whether path is exported to c in c's mode, and every
// address of c gets that line: mountd answers a request with the first
// matching export by client class (an fqdn line beats every subnet line),
// then by etab order (nfs-utils cache.c lookup_export). A line with
// options our sharenfs never yields does not count.
func (t Etab) serves(path string, c NFSClient) bool {
	want, err := parseClient(c.Host)
	if err != nil {
		return false
	}
	own := false
	for _, x := range t[path] {
		if x.dormant {
			// mountd never reads this line (ParseEtab), so it neither
			// serves c nor shadows a line that does
			continue
		}
		cls := etabClass(x.Host)
		if p, ok := x.prefix(); ok && cls == "subnet" && p == want && !own {
			if x.unknownMode || x.broad || x.ReadOnly != c.ReadOnly {
				return false
			}
			own = true
			continue
		}
		if (cls == "fqdn" || (cls == "subnet" && !own)) && x.mayMatch(want) {
			return false
		}
	}
	return own
}

// exposure lists what serves path beyond want: an etab line of path that
// is not exactly one of want (a different network, a name, "*", a broader
// option, the other mode), and every crossmnt line of an ancestor path,
// which exports this volume's mount to its own clients (nfs-utils
// cache.c path_matches: an inherited `sharenfs=on` is "rw,crossmnt" to
// "*" on every ancestor).
func (t Etab) exposure(path string, want []NFSClient) []string {
	var out []string
	for _, x := range t.extra(path, want) {
		out = append(out, x.String())
	}
	slices.Sort(out)
	return out
}

// etabLine is one etab client of a path.
type etabLine struct {
	path string
	c    NFSClient
}

func (l etabLine) String() string {
	s := l.path + " " + l.c.Host + "(" + l.c.etabMode()
	if l.c.crossmnt {
		s += ",crossmnt"
	}
	return s + ")"
}

func (t Etab) extra(path string, want []NFSClient) []etabLine {
	var out []etabLine
	for _, x := range t[path] {
		ok := false
		if p, isNet := x.prefix(); isNet && etabClass(x.Host) == "subnet" && !x.unknownMode && !x.broad {
			for _, w := range want {
				if wp, _ := w.prefix(); wp == p && w.ReadOnly == x.ReadOnly {
					ok = true
				}
			}
		}
		if !ok {
			out = append(out, etabLine{path, x})
		}
	}
	return append(out, t.crossmntAncestors(path)...)
}

// crossmntAncestors lists the crossmnt lines of path's ancestors.
func (t Etab) crossmntAncestors(path string) []etabLine {
	var out []etabLine
	for k, cs := range t {
		if !isAncestor(k, path) {
			continue
		}
		for _, x := range cs {
			if x.crossmnt {
				out = append(out, etabLine{k, x})
			}
		}
	}
	slices.SortFunc(out, func(a, b etabLine) int { return strings.Compare(a.String(), b.String()) })
	return out
}

// covers lists the lines beyond want that may still serve host on path:
// what Unpublish must see gone (want's own lines may serve host by
// design: it was granted twice).
func (t Etab) covers(path, host string, want []NFSClient) []string {
	h, err := parseClient(host)
	if err != nil {
		return nil
	}
	var out []string
	for _, x := range t.extra(path, want) {
		if x.c.mayMatch(h) {
			out = append(out, x.String())
		}
	}
	slices.Sort(out)
	return out
}

func (c NFSClient) etabMode() string {
	if c.unknownMode {
		return "?"
	}
	return c.mode()
}

// isAncestor reports whether dir is a proper ancestor of path
// (cache.c is_subdirectory).
func isAncestor(dir, path string) bool {
	if dir == "/" {
		return len(path) > 1
	}
	return len(path) > len(dir) && strings.HasPrefix(path, dir) && path[len(dir)] == '/'
}

// at returns the table with path's entries read from real: exportfs
// stores each export under its realpath (nfs-utils nfsd_realpath), while
// the endpoint knows the mountpoint property.
func (t Etab) at(path, real string) Etab {
	if path == real {
		return t
	}
	v := make(Etab, len(t)+1)
	for k, cs := range t {
		v[k] = cs
	}
	v[path] = t[real]
	return v
}

// realPath resolves symlinks in an export path like nfsd_realpath; a path
// that cannot be resolved is used as it is.
func realPath(p string) string {
	if !filepath.IsAbs(p) {
		return p
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// EtabReader reads the kernel export table. The endpoint uses it to verify
// what `zfs set sharenfs` cannot report; tests inject a fake.
type EtabReader interface {
	ReadEtab(ctx context.Context) ([]byte, error)
}

// FileEtab reads an etab file; a missing file is an empty table (no NFS
// server has ever exported anything).
type FileEtab string

// DefaultEtab is where nfs-utils keeps the table.
const DefaultEtab FileEtab = "/var/lib/nfs/etab"

func (f FileEtab) ReadEtab(context.Context) ([]byte, error) {
	b, err := os.ReadFile(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// NFSDReader reports how many nfsd threads run. etab alone does not show a
// running server: `exportfs -ra` (every sharenfs change) rewrites it with
// nfs-server stopped. Tests inject a fake; the simulator models one.
type NFSDReader interface {
	NFSDThreads(ctx context.Context) (int, error)
}

// FileNFSD reads a thread count file. A missing file (nfsd module not
// loaded or its filesystem not mounted) is 0 threads. Reading
// /proc/fs/nfsd/threads needs root, which file export needs anyway.
type FileNFSD string

// DefaultNFSD is the kernel's nfsd thread count.
const DefaultNFSD FileNFSD = "/proc/fs/nfsd/threads"

func (f FileNFSD) NFSDThreads(context.Context) (int, error) {
	b, err := os.ReadFile(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

// ---- planners ---------------------------------------------------------------

// exportRow checks what both directions need: a managed filesystem, and
// its client list. A malformed id names no volume.
func (p Planner) exportRow(t Table, volID string) (Row, []NFSClient, bool, error) {
	id, err := issuedVolumeID(volID)
	if err != nil {
		return Row{}, nil, false, err
	}
	// absent is NotFound for publish and done for unpublish
	if err := t.mustCover(id); err != nil {
		return Row{}, nil, false, err
	}
	row, ok := t.Get(id)
	if !ok || !row.OwnedVolume() {
		return Row{}, nil, false, nil
	}
	if row.Kind() == Block {
		return row, nil, true, errorf(FailedPrecondition, "volume %s is a zvol; only filesystems can be NFS-exported", id)
	}
	return row, clientsOf(row), true, nil
}

// clientsOf is the client list a volume is exported to: its local
// sharenfs, when that is in the canonical grammar. Anything else (a
// foreign or received value, or one inherited from the parent) is no list
// of the endpoint's; foreign() tells those apart. A leftover
// <prefix>:nfs_clients, the stored list earlier versions computed sharenfs
// from, is never read here (Reconcile reports it).
func clientsOf(row Row) []NFSClient {
	if !row.ShareNFSLocal {
		return nil
	}
	cs, _ := ParseShareNFS(row.ShareNFS)
	return cs
}

// foreign reports a sharenfs that exports something and that is not the
// endpoint's to write (ADR 0004: ownership of the value, not of entries):
//   - set locally outside the canonical grammar, whoever typed it: options,
//     names, "*", an empty host, "on", overlapping networks (e.g.
//     democratic-csi's driver-wide value, or an admin's "rw=*" over one of
//     ours). A local canonical value is ours, whoever typed it;
//   - received (`zfs recv` of a stream with properties): the sending
//     side's export decision. A local value would silently shadow it, and
//     adopting it would mean parsing options and names the endpoint never
//     writes; it is refused instead. `zfs set sharenfs=off` (local) hands
//     the volume to the endpoint. A received "off" exports nothing and is
//     pinned locally like an inherited one.
func foreign(row Row) bool {
	if row.ShareNFS == "off" {
		return false
	}
	if row.ShareNFSRecv {
		return true
	}
	if !row.ShareNFSLocal {
		return false
	}
	_, canonical := ParseShareNFS(row.ShareNFS)
	return !canonical
}

// escapedShareNFS is a sharenfs whose hosts exports reads differently from
// their spelling, whatever its source (local, inherited or received). OpenZFS
// (zfs-2.4.0, lib/libshare/os/linux/nfs.c nfs_add_entry, :423-438) writes the
// host with %s and escapes nothing, and its validation checks no backslash
// (nfs_validate_shareopts, :511-523). nfs-utils xgettok (support/nfs/xio.c,
// :95-104, master bbb50905) decodes \ooo to one byte, so "*\012" becomes "*"
// then a newline. putexportent (support/nfs/exports.c:278-288) writes that
// byte raw, so the etab line is split: ParseEtab cannot read the host, and
// mountd's getexport (exports.c:948-953) reads "*" as an anonymous client. A
// double quote is dropped and whitespace splits the token, the same way. Such
// a value is never planned on: Publish and Unpublish refuse it, instead of
// reporting a no-op that mountd does not honour.
func escapedShareNFS(row Row) bool {
	return row.ShareNFS != "off" && strings.ContainsAny(row.ShareNFS, "\\\" \t\v")
}

func foreignErr(row Row, what string) error {
	src := "outside the endpoint's grammar (rw=/ro= lists of IPv4 networks with /N, nothing else)"
	if row.ShareNFSRecv {
		src = "received from a replication stream"
	}
	return errorf(FailedPrecondition, "volume %s %s sharenfs=%q, %s; set sharenfs=off on it to let the endpoint manage exports", row.ID, what, row.ShareNFS, src)
}

// exportOps sets sharenfs where it differs from want. An inherited sharenfs
// is always pinned locally: a parent shared to "*" would otherwise keep
// exporting the volume to everyone.
func (p Planner) exportOps(row Row, want []NFSClient) (Plan, error) {
	share := ShareNFS(want)
	if len(share) > maxPropLen {
		return nil, errorf(ResourceExhausted, "volume %s: %d clients exceed the %d-byte sharenfs limit (%d bytes); use a CIDR",
			row.ID, len(want), maxPropLen, len(share))
	}
	if row.ShareNFSLocal && row.ShareNFS == share {
		return nil, nil
	}
	return Plan{{Kind: OpSet, Target: row.Name, Props: map[string]string{"sharenfs": share}}}, nil
}

// reshare re-sets an unchanged sharenfs: libzfs rewrites the exports line
// and re-runs exportfs, which is how a previously failed export is retried.
// `zfs share` is not used: it exits 1 on an already shared dataset.
func reshare(row Row, want []NFSClient) Plan {
	return Plan{{Kind: OpSet, Target: row.Name, Props: map[string]string{"sharenfs": ShareNFS(want)}}}
}

// PlanPublishExport adds client c to volume volID. The same client in the
// same mode is an empty plan (once the kernel serves it); in the other mode
// it is AlreadyExists; a different network overlapping one already
// exported is FailedPrecondition. live is the current kernel export table,
// keyed by the mountpoint. It returns the volume's row, whose Mount is the
// export path.
func (p Planner) PlanPublishExport(t Table, live Etab, volID string, c NFSClient) (Plan, Row, error) {
	row, cs, ok, err := p.exportRow(t, volID)
	if err != nil {
		return nil, Row{}, err
	}
	if !ok {
		return nil, Row{}, errorf(NotFound, "volume %s not found", volID)
	}
	// unmounted with canmount=on: setting sharenfs mounts and shares it
	// (changelist_postfix), which is what a publish asks for
	if !row.Mounted && (row.CanMount != "on" || row.Mount == "none" || row.Mount == "legacy" || row.Mount == "") {
		return nil, Row{}, errorf(FailedPrecondition, "volume %s is not mounted on the storage host and zfs would not mount it (canmount=%s, mountpoint %q): sharenfs would be stored but nothing served",
			row.ID, row.CanMount, row.Mount)
	}
	if foreign(row) || escapedShareNFS(row) {
		return nil, Row{}, foreignErr(row, "has")
	}
	// an ancestor exported with crossmnt (an inherited sharenfs=on is
	// "rw,crossmnt" to "*" on every ancestor) serves this mount to its own
	// clients whatever this volume's sharenfs says
	if x := live.crossmntAncestors(row.Mount); len(x) > 0 {
		var s []string
		for _, l := range x {
			s = append(s, l.String())
		}
		return nil, Row{}, errorf(FailedPrecondition, "volume %s is exported through an ancestor with crossmnt: %s; set sharenfs=off (or drop crossmnt) on the ancestor first",
			row.ID, strings.Join(s, "; "))
	}
	want := cs
	if x, ok := overlap(cs, c); ok {
		switch {
		case x.Host != c.Host:
			return nil, Row{}, errorf(FailedPrecondition, "volume %s is exported to %s, which overlaps %s: nfs-utils applies the first matching line, so both cannot hold; unpublish %s first",
				row.ID, x.Host, c.Host, x.Host)
		case x.ReadOnly != c.ReadOnly:
			return nil, Row{}, errorf(AlreadyExists, "volume %s is already exported to %s %s", row.ID, c.Host, x.mode())
		}
	} else {
		want = sortClients(append(slices.Clone(cs), c))
	}
	// served beyond want before anything changes: refused, and nothing is
	// planned, so a refused Publish never leaves the requested line
	// applied. Only on a local value (ours): its own lines are want's, so
	// a line beyond them is a stale etab (a failed exportfs, which a
	// re-share of the unchanged value clears; the caller tries that once,
	// ErrServedBeyond) or someone else's (another exports file). An
	// inherited value's lines go when ours is pinned; the caller's check
	// after the change covers the rest.
	if x := live.exposure(row.Mount, want); len(x) > 0 && row.ShareNFSLocal {
		return nil, row, &Error{Code: FailedPrecondition, Err: ErrServedBeyond, Msg: fmt.Sprintf(
			"volume %s is served beyond its client list by the NFS export table: %s; remove these exports (an ancestor dataset's sharenfs with crossmnt, e.g. \"on\", or /etc/exports) first",
			row.ID, strings.Join(x, "; "))}
	}
	plan, err := p.exportOps(row, want)
	if err != nil {
		return nil, Row{}, err
	}
	// unchanged but not served (a failed exportfs): re-share once
	if len(plan) == 0 && !live.serves(row.Mount, c) {
		plan = reshare(row, want)
	}
	return plan, row, nil
}

// ErrServedBeyond marks a PlanPublishExport refusal (FailedPrecondition)
// for a volume the export table serves beyond its client list before any
// change. The returned row's own value may clear it with a re-share
// (reshare of clientsOf(row): no property changes) when the extra lines
// are a stale table.
var ErrServedBeyond = errors.New("served beyond the client list")

// publishWant is the client list a successful PlanPublishExport of c on
// row leads to.
func publishWant(row Row, c NFSClient) []NFSClient {
	cs := clientsOf(row)
	if _, ok := overlap(cs, c); ok {
		return cs
	}
	return sortClients(append(cs, c))
}

// unpublishWant is the client list after removing host from row's.
func unpublishWant(row Row, host string) []NFSClient {
	cs := clientsOf(row)
	h, err := parseClient(host)
	if err != nil {
		return cs
	}
	return slices.DeleteFunc(cs, func(x NFSClient) bool {
		px, _ := x.prefix()
		return px == h
	})
}

// PlanUnpublishExport removes host from volume volID. A missing volume, a
// malformed id or a host that is not exported is done; the last host leaves
// sharenfs=off set locally (never inherited: the parent may be shared). It
// returns the row, or a zero Row when there is nothing to verify.
func (p Planner) PlanUnpublishExport(t Table, live Etab, volID, host string) (Plan, Row, error) {
	c, err := ParseClient(host, false)
	if err != nil {
		return nil, Row{}, err
	}
	row, cs, ok, err := p.exportRow(t, volID)
	if !ok {
		if CodeOf(err) == NotFound {
			return nil, Row{}, nil // never issued, so never exported
		}
		return nil, Row{}, err
	}
	if err != nil {
		if row.Kind() == Block {
			return nil, Row{}, nil // a zvol is never NFS-exported
		}
		return nil, Row{}, err
	}
	if escapedShareNFS(row) {
		return nil, Row{}, foreignErr(row, "is exported to "+c.Host+" by")
	}
	want := slices.DeleteFunc(slices.Clone(cs), func(x NFSClient) bool {
		px, _ := x.prefix()
		pc, _ := c.prefix()
		return px == pc
	})
	// served: its own line, or any line beyond want that can match it,
	// e.g. an inherited "rw=" (empty host: everyone) or an admin's "rw=*".
	// A foreign sharenfs is never rewritten; while it serves the host,
	// Unpublish says so instead of reporting the client gone.
	_, isLive := live.Lookup(row.Mount, c.Host)
	isLive = isLive || len(live.covers(row.Mount, c.Host, want)) > 0
	if len(want) == len(cs) {
		// not one of ours; still served means drift or a foreign sharenfs
		switch {
		case !isLive:
			return nil, row, nil
		case foreign(row):
			return nil, Row{}, foreignErr(row, "is exported to "+c.Host+" by")
		}
	}
	plan, err := p.exportOps(row, want)
	if err != nil {
		return nil, Row{}, err
	}
	if len(plan) == 0 && isLive {
		plan = reshare(row, want)
	}
	return plan, row, nil
}
