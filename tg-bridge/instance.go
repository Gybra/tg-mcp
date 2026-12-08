package main

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// An instance is one Telegram account's bridge: its own data directory, loopback
// port and autostart service. The zero value is the default instance, with the
// directory, port and service names tg-mcp has always used.
type Instance struct {
	Name string
}

const (
	firstInstPort = 8200 // named instances use 8200-8299: away from the defaults, whatsapp-mcp's instances and the ephemeral range
	lastInstPort  = 8299
)

var instanceName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)

// ParseInstance validates a name given with --instance.
func ParseInstance(name string) (Instance, error) {
	if name == "default" {
		return Instance{}, errors.New(`"default" is the instance used without --instance; leave the flag out`)
	}
	if !instanceName.MatchString(name) {
		return Instance{}, errors.New("an instance name has 1-32 lowercase letters, digits or hyphens, and starts and ends with a letter or digit")
	}
	return Instance{Name: name}, nil
}

// DataDir derives the instance's directory from the default one. Named instances are
// siblings, so deleting one account's data never touches another's.
func (i Instance) DataDir(defaultDir string) string {
	if i.Name == "" {
		return defaultDir
	}
	return defaultDir + "-" + i.Name
}

// Args prefixes a command with the flag that selects this instance.
func (i Instance) Args(command ...string) []string {
	if i.Name == "" {
		return command
	}
	return append([]string{"--instance", i.Name}, command...)
}

// Command is how the user runs a command for this instance, for messages.
func (i Instance) Command(command ...string) string {
	return strings.Join(append([]string{appName}, i.Args(command...)...), " ")
}

// allocatePort passes record the first port of the range that nothing listens on and no
// other instance next to dataDir uses, so a named instance never shares the default port.
func allocatePort(dataDir string, record func(port int) error) error {
	for port := firstInstPort; port <= lastInstPort; port++ {
		// Holding the port while checking and recording it keeps two instances that
		// allocate at the same time from taking the same one.
		listener, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			continue
		}
		if portRecorded(dataDir, port) {
			listener.Close()
			continue
		}
		err = record(port)
		listener.Close()
		return err
	}
	return fmt.Errorf("no free port between %d and %d for this instance", firstInstPort, lastInstPort)
}

// portRecorded reports whether another instance next to dataDir uses port.
func portRecorded(dataDir string, port int) bool {
	paths, _ := filepath.Glob(filepath.Join(filepath.Dir(dataDir), appName+"-*", configFile))
	for _, path := range paths {
		if dir := filepath.Dir(path); dir != dataDir {
			if app, err := LoadAppConfig(dir); err == nil && app.APIPort == port {
				return true
			}
		}
	}
	return false
}
