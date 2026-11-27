package sandbox

import (
	"fmt"
	"strings"
)

// seatbeltPath is where macOS keeps the tool that applies a profile. It is
// named in full so that a program called sandbox-exec earlier on PATH is
// never taken for it.
const seatbeltPath = "/usr/bin/sandbox-exec"

// seatbeltBase is the part of the profile that does not depend on the
// rules. It starts from nothing: a profile that starts from "allow
// everything" leaves the system services reachable through which a process
// asks another, unconfined one to act for it (opening a file with its
// application, sending an Apple event, loading a launch agent).
const seatbeltBase = `(version 1)
(deny default)
(allow process-exec)
(allow process-fork)
(allow signal (target same-sandbox))
(allow process-info* (target same-sandbox))
(allow sysctl-read)
(allow ipc-posix-sem)
(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo"))
(allow file-write-data file-ioctl (literal "/dev/null") (literal "/dev/zero"))
`

// seatbeltLocalNetwork lets a command listen on and connect to this
// machine's loopback interface and nothing else.
const seatbeltLocalNetwork = `(allow network-bind (local ip "localhost:*"))
(allow network-inbound (local ip "localhost:*"))
(allow network-outbound (remote ip "localhost:*"))
`

// seatbeltTrust lets a program ask the system whether a server's
// certificate can be trusted. Without it an encrypted connection to a
// server whose certificate the program's own list does not cover fails.
const seatbeltTrust = `(allow mach-lookup
  (global-name "com.apple.trustd")
  (global-name "com.apple.trustd.agent")
  (global-name "com.apple.TrustEvaluationAgent")
  (global-name "com.apple.SecurityServer")
  (global-name "com.apple.ocspd"))
`

// seatbeltFullNetwork opens the network, with what looking up a name
// needs. Sockets in the file system stay closed except the name
// resolver's: they lead to services that run unconfined (an SSH agent, a
// container daemon).
const seatbeltFullNetwork = `(allow network*)
(allow system-socket)
(allow mach-lookup
  (global-name "com.apple.dnssd.service")
  (global-name "com.apple.SystemConfiguration.configd")
  (global-name "com.apple.SystemConfiguration.DNSConfiguration")
  (global-name "com.apple.networkd"))
(deny network* (regex #"^/"))
(allow network-outbound (literal "/private/var/run/mDNSResponder"))
`

// seatbeltProfile writes the Seatbelt profile for a policy. Seatbelt
// applies the last rule that matches, so writing the rules parents first
// makes the deepest path decide.
func seatbeltProfile(p *Policy) string {
	var b strings.Builder
	b.WriteString(seatbeltBase)
	b.WriteString("(allow file-read*)\n")
	// What the rules add in the profile's own language comes before the
	// path rules, so that it cannot open a path a rule protects: of two
	// rules that match, the later one counts.
	for _, line := range p.Seatbelt {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	for _, target := range p.paths() {
		q := seatbeltQuote(target)
		verdict := func(ok bool) string {
			if ok {
				return "allow"
			}
			return "deny"
		}
		fmt.Fprintf(&b, "(%s file-read* (subpath %s))\n", verdict(p.Readable(target)), q)
		fmt.Fprintf(&b, "(%s file-write* (subpath %s))\n", verdict(p.Writable(target)), q)
	}
	for _, dir := range p.hiddenParents() {
		fmt.Fprintf(&b, "(allow file-read-metadata (literal %s))\n", seatbeltQuote(dir))
	}
	// Seatbelt decides by path. Renaming a directory above a protected file
	// would give the file a path no rule names.
	for _, dir := range p.guardedParents() {
		fmt.Fprintf(&b, "(deny file-write-unlink (literal %s))\n", seatbeltQuote(dir))
	}
	switch p.Network {
	case NetworkLocal:
		b.WriteString(seatbeltLocalNetwork)
	case NetworkHosts:
		// The way out is the proxy on this machine. The connection through
		// it is the program's own, and so is checking the certificate.
		b.WriteString(seatbeltLocalNetwork)
		b.WriteString(seatbeltTrust)
	case NetworkFull:
		b.WriteString(seatbeltFullNetwork)
		b.WriteString(seatbeltTrust)
	}
	return b.String()
}

// seatbeltQuote writes s as a string of the profile language.
func seatbeltQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
