package main

import (
	// Named apart from the parameter that names the collector's binary.
	byteorder "encoding/binary"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// Running it by itself, on each system.
//
// Three systems, three ways, and the same rule for all of them: write the file
// and then say the one or two commands that start it, rather than running them
// and hoping. Somebody who reads what it wrote before enabling it is being
// careful, not slow, and the commands are the same either way.

// serviceMode is what a unit or a task is written with. It names a binary and
// two paths and nothing secret, and the thing that reads a system unit is the
// init system rather than the account that wrote it.
const serviceMode = 0o644

// agentMode is what the launchd agent is written with. launchd reads an agent
// as the account it belongs to, so closing it costs nothing, and the macOS
// page teaches a hand-written agent that carries the token in
// EnvironmentVariables: one edited that way is already closed.
const agentMode = 0o600

// host is the three things about a machine that decide where a service goes
// and what it is called.
//
// Passed rather than read, so that the launchd agent and the Windows task are
// exercised on whatever machine the tests run on. Reading runtime.GOOS inside
// each of these meant two of the three paths were only ever compiled, and the
// one thing worth knowing about a file for a system you are not on is whether
// the code that writes it runs at all.
type host struct {
	goos    string
	root    bool
	home    string
	appdata string
	// account is who a Windows task runs as and whose logon starts it, as
	// DOMAIN\name. Empty leaves both out, and Task Scheduler then takes the
	// account that registers it.
	account string
}

// anotherHost, when a test sets it, is the machine the setup takes this one
// for, so that a conversation can be taken to its end: as root that end is
// /etc and /var/lib, and otherwise it is the account's own unit.
var anotherHost *host

// thisHost is the machine this is running on.
func thisHost() host {
	if anotherHost != nil {
		return *anotherHost
	}
	home, _ := os.UserHomeDir()
	// Only a task names its account, and only Windows writes one.
	account := ""
	if runtime.GOOS == "windows" {
		if u, err := user.Current(); err == nil {
			account = u.Username
		}
	}
	return host{
		goos:    runtime.GOOS,
		root:    runtime.GOOS != "windows" && os.Geteuid() == 0,
		home:    home,
		appdata: os.Getenv("APPDATA"),
		account: account,
	}
}

// serviceMode is the mode the file for this system is written with.
func (h host) serviceMode() os.FileMode {
	if h.goos == "darwin" {
		return agentMode
	}
	return serviceMode
}

// encode is the bytes of the file for this system. A task is UTF-16LE with a
// byte order mark, because its declaration says UTF-16: the same text in one
// byte a character is a document xmllint and Python's parser both refuse for
// declaring one encoding and holding another, and Windows' own tools write a
// task this way.
func (h host) encode(body string) []byte {
	if h.goos != "windows" {
		return []byte(body)
	}
	units := utf16.Encode([]rune(strings.ReplaceAll(body, "\n", "\r\n")))
	out := make([]byte, 0, 2+2*len(units))
	for _, u := range append([]uint16{0xfeff}, units...) {
		out = byteorder.LittleEndian.AppendUint16(out, u)
	}
	return out
}

// serviceKind is what this system calls a thing that runs by itself, or "" for
// one this does not know how to write.
func serviceKind() string { return thisHost().kind() }

// kind is the same for a named machine.
func (h host) kind() string {
	switch h.goos {
	case "linux":
		return "a systemd service"
	case "darwin":
		return "a launchd agent"
	case "windows":
		return "a scheduled task"
	default:
		return ""
	}
}

// servicePath is where the file goes, per system and per whether this is root.
func servicePath() string { return thisHost().servicePath() }

// servicePath is the same for a named machine.
func (h host) servicePath() string {
	switch h.goos {
	case "linux":
		if h.root {
			return "/etc/systemd/system/ghchronicle.service"
		}
		return filepath.Join(h.home, ".config", "systemd", "user", "ghchronicle.service")
	case "darwin":
		return filepath.Join(h.home, "Library", "LaunchAgents", "io.jmrp.ghchronicle.plist")
	case "windows":
		if h.appdata != "" {
			return filepath.Join(h.appdata, "ghchronicle", "ghchronicle-task.xml")
		}
	}
	return ""
}

// writeService writes it and says how to start it.
func writeService(ask *asker, configPath string) error {
	path := servicePath()
	if path == "" {
		return nil
	}
	return writeServiceAt(ask, configPath, path)
}

// writeServiceAt is the same with the destination given, which is what lets a
// test watch it refuse to replace one.
func writeServiceAt(ask *asker, configPath, path string) error {
	// Before anything is written. A machine that already runs this has a unit
	// at this path, and replacing it without asking is how a guided setup run
	// to try something out takes down the thing it was trying it against.
	if _, err := os.Stat(path); err == nil {
		replace, askErr := ask.yes(path+" is already there. Replace it?", false)
		if askErr != nil {
			return askErr
		}
		if !replace {
			ask.sayf("Left it alone. The configuration above is written; point the")
			ask.sayf("existing service at it, or run this again with -config elsewhere.")
			return nil
		}
	}
	binary, err := os.Executable()
	if err != nil {
		binary = "ghchronicle"
	}
	h := thisHost()
	body, start := h.serviceFile(binary, configPath, credentialsPath(configPath), path)
	//#nosec G703 -- the path is where this system keeps a service, the machine's or the account's own
	if mkErr := os.MkdirAll(filepath.Dir(path), configDirMode); mkErr != nil {
		return mkErr
	}
	// Replaced rather than written over, because a mode is only asked for
	// when a file is created: os.WriteFile kept the 0644 of an agent an
	// earlier release wrote, whatever this one asked.
	if writeErr := replaceFileMode(path, h.encode(body), h.serviceMode()); writeErr != nil {
		return writeErr
	}
	ask.sayf("Wrote %s", path)
	ask.sayf("")
	ask.sayf("Start it with:")
	ask.sayf("")
	for _, line := range start {
		ask.sayf("  %s", line)
	}
	return nil
}

// serviceFile is the unit, the agent or the task, and the commands that start
// whichever it is.
func serviceFile(binary, configPath, envPath, servicePath string) (body string, start []string) {
	return thisHost().serviceFile(binary, configPath, envPath, servicePath)
}

// serviceFile is the same for a named machine.
func (h host) serviceFile(binary, configPath, envPath, servicePath string) (body string, start []string) {
	switch h.goos {
	case "linux":
		return systemdUnit(binary, configPath, envPath, h), h.systemdCommands()
	case "darwin":
		return launchdPlist(binary, configPath, envPath), []string{
			"launchctl load " + config.QuotePathFor(h.goos, servicePath),
		}
	case "windows":
		return windowsTask(binary, configPath, envPath, h.account), []string{
			`schtasks /create /tn ghchronicle /xml "` + servicePath + `"`,
			"schtasks /run /tn ghchronicle",
		}
	}
	return "", nil
}

// systemdUnit is the unit, with the hardening a collector can take: it reads a
// token, writes one state file and talks to the network, so everything else
// can be taken away from it.
func systemdUnit(binary, configPath, envPath string, h host) string {
	return fmt.Sprintf(`[Unit]
Description=ghchronicle, GitHub metrics collector
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s -config %s
EnvironmentFile=%s
Restart=on-failure
RestartSec=30

# It reads a token, writes its state file and talks to GitHub. Nothing else.
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%s
ProtectKernelTunables=true
ProtectControlGroups=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX

[Install]
WantedBy=%s
`, systemdWord(binary, true), systemdWord(configPath, true), systemdSpecifiers(envPath),
		systemdWord(filepath.Dir(defaultStatePath()), false), h.systemdTarget())
}

// systemdWord is one word of a unit's command line or of a list of paths, as
// systemd reads it back. A word of nothing but letters, digits and
// _-./:@+=, is written as it is, but for the % systemd reads as a specifier;
// any other is double quoted, with a backslash and a double quote escaped. A
// space split the path in two, and a % in a directory name was replaced by
// what its specifier stands for, so the unit started a binary that is not
// there or read a configuration nobody wrote.
//
// dollars is for ExecStart=, where systemd replaces $NAME and ${NAME} with
// the environment and reads $$ as a dollar sign. In ReadWritePaths= a dollar
// is itself, and $$ would be two.
func systemdWord(s string, dollars bool) string {
	quote := strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') &&
			!strings.ContainsRune("_-./:@+=,%", r)
	})
	pairs := []string{"%", "%%"}
	if dollars {
		pairs = append(pairs, "$", "$$")
	}
	if quote {
		pairs = append(pairs, `\`, `\\`, `"`, `\"`)
	}
	s = strings.NewReplacer(pairs...).Replace(s)
	if quote {
		return `"` + s + `"`
	}
	return s
}

// systemdSpecifiers is a value systemd takes whole, as it takes the path of
// EnvironmentFile=: a quote there would be part of the name, so only the %
// it reads as a specifier is doubled.
func systemdSpecifiers(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

// systemdTarget differs between a machine's own service and an account's.
func (h host) systemdTarget() string {
	if h.root {
		return "multi-user.target"
	}
	return "default.target"
}

// systemdCommands start it, as the machine or as the account.
func (h host) systemdCommands() []string {
	if h.root {
		return []string{
			"systemctl daemon-reload",
			"systemctl enable --now ghchronicle",
			"journalctl -u ghchronicle -f",
		}
	}
	return []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable --now ghchronicle",
		"loginctl enable-linger $USER   # so it keeps running when you log out",
		"journalctl --user -u ghchronicle -f",
	}
}

// launchdPlist is the agent. KeepAlive rather than RunAtLoad alone, so it comes
// back the way the systemd unit does.
//
// launchd has no EnvironmentFile and starts the binary with no shell in
// between, so the agent hands the credentials file to the binary, which reads
// it itself. Up to 2.8.x it set a variable naming the file that nothing read,
// and every agent started without a token, exited, and was started again by
// KeepAlive.
func launchdPlist(binary, configPath, envPath string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>io.jmrp.ghchronicle</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>-config</string>
    <string>%s</string>
    <string>-env-file</string>
    <string>%s</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>/tmp/ghchronicle.log</string>
  <key>StandardErrorPath</key><string>/tmp/ghchronicle.log</string>
</dict>
</plist>
`, xmlText(binary), xmlText(configPath), xmlText(envPath))
}

// windowsTask is the task, as an XML schtasks takes: started at the account's
// logon and left running, so each family keeps its own cadence, and started
// again a minute after it fails. A task has no environment of its own to give,
// so the credentials file goes to the binary, which reads it itself.
//
// At the account's own logon and as that account, not at boot: a boot trigger
// belongs to the machine and takes an administrator to register, and the task
// named no principal to run as. The two battery settings turn Task
// Scheduler's defaults round, which would not start it on a laptop on battery
// and would stop it when the charger came out.
func windowsTask(binary, configPath, envPath, account string) string {
	userID := ""
	if account != "" {
		userID = "<UserId>" + xmlText(account) + "</UserId>"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>ghchronicle, GitHub metrics collector</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger><Enabled>true</Enabled>%s</LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">%s<LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RestartOnFailure><Interval>PT1M</Interval><Count>3</Count></RestartOnFailure>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
      <Arguments>-config "%s" -env-file "%s"</Arguments>
    </Exec>
  </Actions>
</Task>
`, userID, userID, xmlText(binary), xmlText(configPath), xmlText(envPath))
}

// xmlText is s as the text of an XML element: a folder called R&D made either
// file a document no parser takes. The three named escapes every XML reader
// knows, and no numeric reference, so nothing hangs on how far a reader goes
// beyond them.
func xmlText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// hiddenReader reads a line without echoing it, where the terminal can be told
// to stop echoing. Elsewhere it is nil and the secret is typed in the open,
// which is what a pipe does and is the honest answer for one.
func hiddenReader(in *os.File) func() (string, error) {
	if !interactive(in) {
		return nil
	}
	return func() (string, error) {
		line, err := readHidden(in)
		return strings.TrimSpace(line), err
	}
}
