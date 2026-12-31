// pluginctl manages explicitly trusted executable plugin releases.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/consize-oss/consize/internal/config"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/consize-oss/consize/pkg/plugin/marketplace"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: pluginctl catalog|install|updates|activate|rollback|disable|remove|status|history|keygen|artifact|sign|init")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "init":
		dir := fs.String("dir", "", "New plugin project directory (must not exist)")
		module := fs.String("module", "", "Go module path for the plugin project")
		id := fs.String("id", "", "Plugin ID (lowercase letters, digits, dot, underscore, hyphen)")
		name := fs.String("name", "", "Plugin display name")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return scaffold(*dir, *module, *id, *name)
	case "catalog", "install", "updates":
		url := fs.String("catalog", "", "HTTPS signed catalog URL")
		keyPath := fs.String("public-key", "", "Trusted publisher public key file (base64 Ed25519)")
		id := fs.String("id", "", "Plugin ID")
		version := fs.String("version", "", "Exact version; no implicit latest")
		root := fs.String("dir", ".consize/plugins", "Install root")
		catalogFile := fs.String("catalog-file", "", "Signed catalog on disk, for offline use")
		artifact := fs.String("artifact", "", "Plugin binary on disk, for offline install")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		key, err := marketplace.PublicKey(*keyPath)
		if err != nil {
			return err
		}
		e, c, err := loadCatalog(context.Background(), *url, *catalogFile, key)
		if err != nil {
			return err
		}
		if args[0] == "catalog" {
			return json.NewEncoder(os.Stdout).Encode(c)
		}
		if args[0] == "updates" {
			if *id == "" {
				return errors.New("updates requires id")
			}
			revoked, err := marketplace.ApplyRevocations(*root, *id, c)
			if err != nil {
				return err
			}
			updates, err := marketplace.Updates(c, marketplace.Fingerprint(key), *root, *id, runtime.GOOS, runtime.GOARCH)
			if err != nil && !errors.Is(err, marketplace.ErrNoState) {
				return err
			}
			if err == nil {
				if err = marketplace.SaveUpdateCheck(*root, *id, updates); err != nil {
					return err
				}
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"new_revocations": revoked, "updates": updates})
		}
		if *id == "" || *version == "" {
			return errors.New("install requires id and exact version")
		}
		var path string
		if *artifact != "" {
			path, err = marketplace.InstallFile(*root, e, key, *id, *version, *artifact)
		} else {
			path, err = marketplace.Install(context.Background(), *root, e, key, *id, *version)
		}
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"installed_directory": path, "status": "installed_not_enabled"})
	case "history":
		root := fs.String("dir", ".consize/plugins", "Install root")
		id := fs.String("id", "", "Plugin ID; all plugins when empty")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		operations, err := marketplace.History(*root, *id)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(operations)
	case "activate", "rollback", "disable", "remove", "status":
		activating := args[0] == "activate" || args[0] == "rollback"
		var root *string
		if !activating {
			root = fs.String("dir", ".consize/plugins", "Install root")
		}
		id := fs.String("id", "", "Plugin ID")
		var version, runtimeConfig, approve *string
		var downgrade, blockAll, purge *bool
		if args[0] == "activate" || args[0] == "remove" {
			version = fs.String("version", "", "Exact installed version")
		}
		if activating {
			runtimeConfig = fs.String("runtime-config", "", "Consize configuration file the runtime starts with")
		}
		if args[0] == "activate" {
			downgrade = fs.Bool("allow-downgrade", false, "Permit activating an older or unordered version")
			approve = fs.String("approve", "", "Digest of the permissions reviewed for this version")
		}
		if args[0] == "disable" {
			blockAll = fs.Bool("all", false, "Also stop inspection and rollback, for a compromised plugin")
		}
		if args[0] == "remove" {
			purge = fs.Bool("purge", false, "Delete the files; changes made by this release can no longer be rolled back")
		}
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *id == "" || (version != nil && *version == "") {
			return errors.New(args[0] + " requires id, and an exact version where applicable")
		}
		var opts marketplace.ActivateOptions
		if activating {
			dir, fromRuntime, err := runtimePlugin(*runtimeConfig, *id)
			if err != nil {
				return err
			}
			root, opts = &dir, fromRuntime
		}
		var state marketplace.State
		var err error
		switch args[0] {
		case "activate":
			opts.AllowDowngrade, opts.Approve = *downgrade, *approve
			state, err = marketplace.Activate(context.Background(), *root, *id, *version, opts)
		case "rollback":
			state, err = marketplace.Rollback(context.Background(), *root, *id, opts)
		case "disable":
			state, err = marketplace.Disable(*root, *id, *blockAll)
		case "remove":
			if err = marketplace.Remove(*root, *id, *version, *purge); err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]string{"id": *id, "version": *version, "status": "removed"})
		case "status":
			state, err = marketplace.ReadState(*root, *id)
		}
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(state)
	case "keygen":
		private := fs.String("private-key", "", "New private key file (must not exist)")
		public := fs.String("public-key", "", "New public key file (must not exist)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		if err = writeNew(*private, base64.StdEncoding.EncodeToString(privateKey)+"\n", 0600); err != nil {
			return err
		}
		return writeNew(*public, base64.StdEncoding.EncodeToString(publicKey)+"\n", 0644)
	case "artifact":
		binary := fs.String("binary", "", "Built plugin executable")
		manifest := fs.String("manifest", "", "Plugin manifest JSON file")
		url := fs.String("url", "", "Published HTTPS binary URL")
		osName := fs.String("os", "", "Target OS")
		arch := fs.String("arch", "", "Target architecture")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var m plugin.Manifest
		b, err := os.ReadFile(*manifest)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(b, &m); err != nil {
			return err
		}
		f, err := os.Open(*binary)
		if err != nil {
			return err
		}
		defer f.Close()
		hash := sha256.New()
		n, err := io.Copy(hash, f)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(marketplace.Release{Manifest: m, OS: *osName, Arch: *arch, URL: *url, SHA256: hex.EncodeToString(hash.Sum(nil)), Size: n})
	case "sign":
		input := fs.String("input", "", "Catalog JSON file")
		keyPath := fs.String("private-key", "", "Publisher private key file (base64 Ed25519)")
		output := fs.String("out", "", "Signed catalog destination (must not exist)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		payload, err := os.ReadFile(*input)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(*keyPath)
		if err != nil {
			return err
		}
		var keyString string
		for _, c := range b {
			if c != '\n' && c != '\r' {
				keyString += string(c)
			}
		}
		key, err := base64.StdEncoding.DecodeString(keyString)
		if err != nil || len(key) != ed25519.PrivateKeySize {
			return errors.New("invalid Ed25519 private key")
		}
		private := ed25519.PrivateKey(key)
		e := marketplace.Envelope{Payload: base64.StdEncoding.EncodeToString(payload), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(private, payload))}
		if _, err = marketplace.Verify(e, private.Public().(ed25519.PublicKey), true); err != nil {
			return err
		}
		f, err := os.OpenFile(*output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		if err = json.NewEncoder(f).Encode(e); err != nil {
			return err
		}
		return f.Sync()
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func writeNew(path, content string, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	return errors.Join(err, f.Sync(), f.Close())
}

// loadCatalog reads a signed catalog from exactly one of a URL or a file.
func loadCatalog(ctx context.Context, url, file string, key ed25519.PublicKey) (marketplace.Envelope, marketplace.Catalog, error) {
	var e marketplace.Envelope
	if (url == "") == (file == "") {
		return e, marketplace.Catalog{}, errors.New("set exactly one of catalog or catalog-file")
	}
	if url != "" {
		return marketplace.Fetch(ctx, url, key)
	}
	f, err := os.Open(file)
	if err != nil {
		return e, marketplace.Catalog{}, err
	}
	defer f.Close()
	if err = json.NewDecoder(io.LimitReader(f, 4<<20)).Decode(&e); err != nil {
		return e, marketplace.Catalog{}, err
	}
	c, err := marketplace.Verify(e, key, true)
	return e, c, err
}

// runtimePlugin returns the install root, publisher key and configuration that
// the runtime uses for a plugin, so activation checks exactly those.
func runtimePlugin(path, id string) (string, marketplace.ActivateOptions, error) {
	var opts marketplace.ActivateOptions
	if path == "" {
		return "", opts, errors.New("runtime-config is required")
	}
	cfg, err := config.LoadBootstrap(path)
	if err != nil {
		return "", opts, err
	}
	var matches []marketplace.ExternalConfig
	for _, external := range cfg.ExternalPlugins {
		if external.PluginID == id && external.Root != "" && external.Directory == "" {
			matches = append(matches, external)
		}
	}
	if len(matches) != 1 {
		return "", opts, fmt.Errorf("runtime config needs one external_plugins entry with root and plugin_id %q; a directory entry pins one version and ignores activation", id)
	}
	entry := matches[0]
	// A relative path would resolve differently here and in the runtime.
	if !filepath.IsAbs(entry.Root) || !filepath.IsAbs(entry.PublicKeyPath) {
		return "", opts, errors.New("root and public_key_path must be absolute paths in the runtime config")
	}
	opts.PublicKeyPath, opts.Config = entry.PublicKeyPath, entry.Config
	return entry.Root, opts, nil
}
