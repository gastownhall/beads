package main

import (
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/credhelper"
)

// Read the credentials file once through a checked descriptor. A host section is
// eligible only for an explicit credentials selection at the requested mount.
func credentialProviders(scope string) ([]providerSpec, error) {
	path := configfile.CredentialsFilePath()
	if !filepath.IsAbs(path) || config.IsDotenvKey("BEADS_CREDENTIALS_FILE") {
		return nil, errTrust
	}
	f, err := openPersonalFile(path)
	if config.IsAbsentPath(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errTrust
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !providerOwner(st) || st.Mode().Perm()&0077 != 0 || st.Size() > 1<<20 {
		return nil, errTrust
	}
	sections, err := configfile.RemoteSections(f)
	if err != nil {
		return nil, errTrust
	}
	var hosts []string
	if scope != "" {
		u, err := url.Parse(scope)
		if err != nil {
			return nil, errTrust
		}
		port, _ := strconv.Atoi(u.Port())
		hosts = configfile.CredentialsSectionKeys(u.Hostname(), port)
	}
	var out []providerSpec
	for _, sec := range sections {
		id, endpoint := "credentials", scope
		if strings.HasPrefix(sec.Name, `remote "`) {
			id = strings.TrimSuffix(strings.TrimPrefix(sec.Name, `remote "`), `"`)
			if !personalName.MatchString(id) || sec.Name != `remote "`+id+`"` || id == "credentials" || id == "linked-bearer" {
				return nil, remoteProblem("conflict", "invalid or reserved remote provider ID")
			}
			u, e := url.Parse(sec.Keys["endpoint"])
			if e != nil {
				return nil, errTrust
			}
			endpoint, e = httpclient.LoginScope(u)
			if e != nil {
				return nil, errTrust
			}
			delete(sec.Keys, "endpoint")
		} else if !slices.Contains(hosts, sec.Name) {
			continue
		}
		if len(sec.DuplicateKeys) > 0 || len(sec.CaseVariantKeys) > 0 {
			return nil, errTrust
		}
		p := providerSpec{ID: id, Resources: []string{endpoint}, source: path + "[" + sec.Name + "]", method: sec.Keys["method"]}
		if p.method == "helper" {
			cfg, e := credhelper.ParseSection(id, sec.Keys, nil, nil)
			if e != nil || strings.TrimSpace(cfg.Keys["account"]) == "" {
				return nil, remoteProblem("invalid", "provider %s: check helper, helper.account and helper keys", id)
			}
			p.Helper, p.Config = cfg.Helper, cfg.Keys
		} else {
			sec.NamedMount = endpoint
			n, e := httpclient.NewNamedSection(sec)
			if e != nil {
				return nil, remoteProblem("invalid", "provider %s: check the credentials section and method keys", id)
			}
			p.section = &n
			if p.method != "" {
				p.Config = sec.Keys
			}
			if p.method == "" {
				p.method = "password"
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func allProviders(scope string) ([]providerSpec, error) {
	if !ownerChecked {
		// No external provider is trusted where bd cannot check who owns the
		// files that define one; the linked bearer provider still works.
		noteProvidersIgnored()
		return nil, nil
	}
	entries, err := providerCatalog()
	if err != nil {
		return nil, err
	}
	for _, p := range entries {
		if p.ID == "credentials" {
			return nil, remoteProblem("conflict", "credentials is reserved for the host and port section")
		}
	}
	extra, err := credentialProviders(scope)
	if err != nil {
		return nil, err
	}
	entries = append(entries, extra...)
	seen := map[string]bool{}
	for _, p := range entries {
		if seen[p.ID] {
			return nil, remoteProblem("conflict", "duplicate provider ID %s, keep one definition", p.ID)
		}
		seen[p.ID] = true
	}
	return entries, nil
}

func (p providerSpec) identity() string {
	switch p.method {
	case "password":
		return "password\x00" + p.source
	case "client_credentials":
		// The grant, not only the client: sections that differ only in
		// scope, audience or resource mint different tokens.
		return fmt.Sprintf("machine\x00%s\x00%s\x00%s\x00%s\x00%s", p.Config["token_endpoint"], p.Config["client_id"], p.Config["scope"], p.Config["audience"], p.Config["resource"])
	}
	path, err := filepath.EvalSymlinks(p.Helper)
	if err != nil {
		path = p.Helper
	}
	id := path + "\x00" + p.Config["account"]
	if p.NewLogin {
		// A new-login account is the one bd derives for the provider ID and
		// the resource (OnboardingAccount), which is not in config. Without
		// it, two new-login IDs sharing a helper at one endpoint would share
		// one handle: one session, one account lock and one logout.
		id += "\x00onboarding\x00" + p.OnboardingAccount
	}
	return id
}

func remoteStatus(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		r, err := config.LoadPersonalRemotes()
		if err != nil {
			return remoteExit(err)
		}
		name, _, err := ambientRemote(r)
		if err != nil {
			return remoteExit(err)
		}
		if name == "" || hasLocalSelector(cmd) {
			return remoteExit(remoteProblem("missing", "select a named remote%s", ambientOffHint()))
		}
		args = []string{name}
	}
	reports, err := bearerSubjects(cmd, args)
	if err != nil {
		return remoteExit(err)
	}
	row := reports[0]
	check, _ := cmd.Flags().GetBool("check")
	result := map[string]any{"name": row.Name, "checked": check}
	err = inspectSelection(row.entry, check, result)
	if err != nil {
		result["error"] = classifyRemote(err)
	}
	if jsonOutput {
		if e := outputJSON(result); e != nil {
			return e
		}
		if err != nil {
			return SilentExit()
		}
	} else if err != nil {
		return remoteExit(err)
	} else if quietFlag {
		return nil
	} else if result["provider"] == nil {
		fmt.Printf("%s: no selected login\n", row.Name)
	} else {
		fmt.Printf("Remote: %s\nProvider: %s\nConfiguration: %s\nMethod: %s\nSource: %s\n", row.Name, result["providerName"], result["provider"], result["method"], result["source"])
		if grant, ok := result["grant"]; ok {
			fmt.Println("Grant:", grant)
		}
		if cache, ok := result["cache"].(*httpclient.CacheStatus); ok && cache != nil {
			fmt.Println("Cache:", authCacheLine(cache))
		}
		if check {
			fmt.Println("Protected access: accepted")
		} else {
			fmt.Println("Protected access: not checked")
		}
	}
	return nil
}

func inspectSelection(entry config.NamedRemote, check bool, result map[string]any) error {
	unavailable := remoteProblem("unavailable", "no usable selected login, run bd remote login NAME --provider ID")
	if entry.Account == "" && !check {
		return nil
	}
	if entry.Account == "" {
		return unavailable
	}
	target, err := remoteEndpoint(entry)
	if err != nil {
		return unavailable
	}
	scope, err := httpclient.LoginScope(target.BaseURL)
	if err != nil {
		return unavailable
	}
	file, err := loginFile()
	if err != nil {
		return unavailable
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return unavailable
	}
	account, ok := book.row(scope).Accounts[entry.Account]
	if !ok && !check {
		return nil
	}
	if !ok || account.Provider != entry.Provider {
		return unavailable
	}
	account.display().add(result)
	var external *remoteAccount
	var token string
	if account.Provider != "" {
		result["provider"] = account.Provider
		p, e := account.installed(scope)
		if e != nil {
			return unavailable
		}
		method := p.method
		if method == "" {
			method = "helper"
		}
		result["method"] = method
		if !jsonOutput {
			result["source"] = "local helper catalog"
			if p.source != "" {
				result["source"] = "credentials file (named section)"
				if p.ID == "credentials" {
					result["source"] = "credentials file (host and port)"
				}
			}
			if p.section != nil {
				result["cache"] = p.section.CacheStatus()
			} else if cfg, t, e := p.helper(scope); e == nil {
				state := credhelper.Describe(cfg, p.Helper, t)
				result["cache"] = &httpclient.CacheStatus{Mode: httpclient.CacheProcess, State: state.State}
			}
		}
		external = &account
	} else {
		result["provider"] = "bearer"
		result["method"] = "bearer"
		if !jsonOutput {
			switch {
			case account.Env != "":
				result["source"] = "environment variable"
			case account.Store == inKeychain:
				result["source"] = "OS keychain"
			case account.Store == inFileStore:
				result["source"] = "private file store"
			default:
				result["source"] = "OS keychain or private file store"
			}
		}
		if check {
			token, err = account.token(scope, entry.Account)
			if err != nil {
				return unavailable
			}
		}
	}
	if !check {
		return nil
	}
	if err := verifyLogin(target, scope, token, &entry, external, nil); err != nil {
		if classifyRemote(err).Code == "rejected" {
			result["accepted"] = false
			return remoteProblem("rejected", "service rejected the selected login")
		}
		return remoteProblem("unavailable", "could not verify protected access")
	}
	result["accepted"] = true
	return nil
}
