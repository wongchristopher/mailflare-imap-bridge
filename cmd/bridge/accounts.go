package main

import (
	"fmt"
	"io"
	"slices"

	"mailflare-imap-bridge/internal/accounts"
	"mailflare-imap-bridge/internal/config"
)

const accountsUsage = `usage: bridge accounts list
       bridge accounts add <address>...
       bridge accounts remove <address>...

The bridge serves the addresses listed under accounts in bridge.toml plus those in the
accounts file (BRIDGE_ACCOUNTS_FILE, default /data/accounts.txt). add and remove edit the
accounts file; an address listed in bridge.toml has to be removed there. A running bridge
picks up changes within a few seconds. Removing an address also deletes its local cache;
the mail itself stays in Mailflare.`

// servedAccounts is every address the bridge should serve: bridge.toml's list and the
// accounts file's, de-duplicated and sorted.
func servedAccounts(accountsFile string) ([]string, error) {
	fromConfig, err := config.FileAccounts()
	if err != nil {
		return nil, err
	}
	fromFile, err := accounts.Load(accountsFile)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var all []string
	for _, a := range append(fromConfig, fromFile...) {
		if !seen[a] {
			seen[a] = true
			all = append(all, a)
		}
	}
	slices.Sort(all)
	return all, nil
}

// accountsCmd runs "bridge accounts ..." and returns the exit code.
func accountsCmd(args []string, stdout, stderr io.Writer) int {
	dataDir, path := config.Paths()
	if len(args) == 0 {
		fmt.Fprintln(stderr, accountsUsage)
		return 2
	}
	switch args[0] {
	case "list":
		addrs, err := servedAccounts(path)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		inConfig, _ := config.FileAccounts()
		reg, err := accounts.OpenRegistry(dataDir + "/registry.json")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if len(addrs) == 0 {
			fmt.Fprintf(stdout, "no accounts (bridge.toml and %s list none)\n", path)
		}
		for _, a := range addrs {
			state := "not loaded yet"
			if _, ok := reg.UserID(a); ok {
				state = "registered"
			}
			from := "accounts file"
			if slices.Contains(inConfig, a) {
				from = "bridge.toml"
			}
			fmt.Fprintf(stdout, "%-40s %-14s %s\n", a, state, from)
		}
		listed := map[string]bool{}
		for _, a := range addrs {
			listed[a] = true
		}
		for _, a := range reg.Addresses() {
			if !listed[a] {
				fmt.Fprintf(stdout, "%-40s removed from file; cache is deleted when the bridge sees it\n", a)
			}
		}
		return 0
	case "add", "remove":
		if len(args) < 2 {
			fmt.Fprintln(stderr, accountsUsage)
			return 2
		}
		code := 0
		inConfig, cerr := config.FileAccounts()
		if cerr != nil {
			fmt.Fprintln(stderr, cerr)
			return 1
		}
		for _, a := range args[1:] {
			listedInConfig := false
			if n, err := accounts.Normalize(a); err == nil {
				listedInConfig = slices.Contains(inConfig, n)
			}
			if args[0] == "add" {
				if listedInConfig {
					fmt.Fprintf(stdout, "%s: already listed in bridge.toml\n", a)
					continue
				}
				changed, err := accounts.Add(path, a)
				switch {
				case err != nil:
					fmt.Fprintf(stderr, "%s: %v\n", a, err)
					code = 1
				case changed:
					fmt.Fprintf(stdout, "%s: added\n", a)
				default:
					fmt.Fprintf(stdout, "%s: already listed\n", a)
				}
				continue
			}
			changed, err := accounts.Remove(path, a)
			switch {
			case err != nil:
				fmt.Fprintf(stderr, "%s: %v\n", a, err)
				code = 1
			case listedInConfig:
				// Still served: only the user can edit their config file.
				fmt.Fprintf(stderr, "%s: is listed in bridge.toml; remove it from accounts there (it stays served until you do)\n", a)
				code = 1
			case changed:
				fmt.Fprintf(stdout, "%s: removed\n", a)
			default:
				fmt.Fprintf(stdout, "%s: not listed\n", a)
			}
		}
		return code
	default:
		fmt.Fprintln(stderr, accountsUsage)
		return 2
	}
}
