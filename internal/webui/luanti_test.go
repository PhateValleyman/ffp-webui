package webui

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// SQLite fixtures generated with Python sqlite3 (page_size=512): auth has
// alice (overflow password) + player00..player39 and privileges; the WAL
// fixture keeps its data only in the -wal file.
const luantiAuthFixtureB64 = "U1FMaXRlIGZvcm1hdCAzAAIAAQEAQCAgAAAAAwAAAA4AAAAAAAAAAAAAAAIAAAAEAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAADAC52iQUAAAAAAgAAAAAABwAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAFAAAAAgH2AAAAAA4B+wH2AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAACyIAAAAKDQIAAAABAe8AAAAADQHvAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAwMAx0BcGxheWVyMTYSDQAAAAEB9gAB9gAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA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eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eAAAAAB4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eATSDQAAAA0ANQABMQEcAQcA8gDdAMgAswCeAIkAdABfAEoANQAAAAAAAAAAAAAAAAAAAAAAAAATDQUAHRUCcGxheWVyMTFoYXNoA/MTDAUAHRUCcGxheWVyMTBoYXNoA/ITCwUAHRUCcGxheWVyMDloYXNoA/ETCgUAHRUCcGxheWVyMDhoYXNoA/ATCQUAHRUCcGxheWVyMDdoYXNoA+8TCAUAHRUCcGxheWVyMDZoYXNoA+4TBwUAHRUCcGxheWVyMDVoYXNoA+0TBgUAHRUCcGxheWVyMDRoYXNoA+wTBQUAHRUCcGxheWVyMDNoYXNoA+sTBAUAHRUCcGxheWVyMDJoYXNoA+oTAwUAHRUCcGxheWVyMDFoYXNoA+kTAgUAHRUCcGxheWVyMDBoYXNoA+iJQAEGABeScwJhbGljZSMxI3h4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eAAAAAgNAAAAFQBHAAHrAdYBwQGsAZcBggFtAVgBQwEuARkBBADvANoAxQCwAJsAhgBxAFwARwAAAAAAAAAAAAAAAAAAAAAAAAAAABMiBQAdFQJwbGF5ZXIzMmhhc2gECBMhBQAdFQJwbGF5ZXIzMWhhc2gEBxMgBQAdFQJwbGF5ZXIzMGhhc2gEBhMfBQAdFQJwbGF5ZXIyOWhhc2gEBRMeBQAdFQJwbGF5ZXIyOGhhc2gEBBMdBQAdFQJwbGF5ZXIyN2hhc2gEAxMcBQAdFQJwbGF5ZXIyNmhhc2gEAhMbBQAdFQJwbGF5ZXIyNWhhc2gEARMaBQAdFQJwbGF5ZXIyNGhhc2gEABMZBQAdFQJwbGF5ZXIyM2hhc2gD/xMYBQAdFQJwbGF5ZXIyMmhhc2gD/hMXBQAdFQJwbGF5ZXIyMWhhc2gD/RMWBQAdFQJwbGF5ZXIyMGhhc2gD/BMVBQAdFQJwbGF5ZXIxOWhhc2gD+xMUBQAdFQJwbGF5ZXIxOGhhc2gD+hMTBQAdFQJwbGF5ZXIxN2hhc2gD+RMSBQAdFQJwbGF5ZXIxNmhhc2gD+BMRBQAdFQJwbGF5ZXIxNWhhc2gD9xMQBQAdFQJwbGF5ZXIxNGhhc2gD9hMPBQAdFQJwbGF5ZXIxM2hhc2gD9RMOBQAdFQJwbGF5ZXIxMmhhc2gD9AoAAAARAScAAfcB6gHdAdABwwG2AakBnAGPAYIBdQFoAVsBTgFBATQBJwEaAQ0BAADzAOYA2QDMAL8AsgClAJgAiwB+AHEAZABXAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAMAx0BcGxheWVyMTURDAMdAXBsYXllcjE0EAwDHQFwbGF5ZXIxMw8MAx0BcGxheWVyMTIODAMdAXBsYXllcjExDQwDHQFwbGF5ZXIxMAwMAx0BcGxheWVyMDkLDAMdAXBsYXllcjA4CgwDHQFwbGF5ZXIwNwkMAx0BcGxheWVyMDYIDAMdAXBsYXllcjA1BwwDHQFwbGF5ZXIwNAYMAx0BcGxheWVyMDMFDAMdAXBsYXllcjAyBAwDHQFwbGF5ZXIwMQMMAx0BcGxheWVyMDACCAMXCWFsaWNlCgAAABcA1QAB8wHmAdkBzAG/AbIBpQGYAYsBfgFxAWQBVwFKAT0BMAEjARYBCQD8AO8A4gDVAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAADAMdAXBsYXllcjM5KQwDHQFwbGF5ZXIzOCgMAx0BcGxheWVyMzcnDAMdAXBsYXllcjM2JgwDHQFwbGF5ZXIzNSUMAx0BcGxheWVyMzQkDAMdAXBsYXllcjMzIwwDHQFwbGF5ZXIzMiIMAx0BcGxheWVyMzEhDAMdAXBsYXllcjMwIAwDHQFwbGF5ZXIyOR8MAx0BcGxheWVyMjgeDAMdAXBsYXllcjI3HQwDHQFwbGF5ZXIyNhwMAx0BcGxheWVyMjUbDAMdAXBsYXllcjI0GgwDHQFwbGF5ZXIyMxkMAx0BcGxheWVyMjIYDAMdAXBsYXllcjIxFwwDHQFwbGF5ZXIyMBYMAx0BcGxheWVyMTkVDAMdAXBsYXllcjE4FAwDHQFwbGF5ZXIxNxMNAAAABwFtAAHrAdYBwQGsAZcBggFtAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABMpBQAdFQJwbGF5ZXIzOWhhc2gEDxMoBQAdFQJwbGF5ZXIzOGhhc2gEDhMnBQAdFQJwbGF5ZXIzN2hhc2gEDRMmBQAdFQJwbGF5ZXIzNmhhc2gEDBMlBQAdFQJwbGF5ZXIzNWhhc2gECxMkBQAdFQJwbGF5ZXIzNGhhc2gEChMjBQAdFQJwbGF5ZXIzM2hhc2gECQ=="
const luantiWALMainB64 = "U1FMaXRlIGZvcm1hdCAzAAIAAgIAQCAgAAAAAQAAAAEAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABAC52iQ0AAAAAAgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
const luantiWALWalB64 = "N38GggAt4hgAAAIAAAAAAD4f24mjo+gHXqYiUR5onZkAAAABAAAAAD4f24mjo+gHpzVxSnSfYC9TUUxpdGUgZm9ybWF0IDMAAgACAgBAICAAAAACAAAABAAAAAAAAAAAAAAAAQAAAAQAAAAAAAAAAAAAAAEAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAIALnaJDQH4AAMA6QABOwHPAOkAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAFADBhcrKwFZdGFibGVzcWxpdGVfc2VxdWVuY2VzcWxpdGVfc2VxdWVuY2UEQ1JFQVRFIFRBQkxFIHNxbGl0ZV9zZXF1ZW5jZShuYW1lLHNlcSmBEQEHFxUVAYIFdGFibGVhdXRoYXV0aAJDUkVBVEUgVEFCTEUgYXV0aCAoaWQgSU5URUdFUiBQUklNQVJZIEtFWSBBVVRPSU5DUkVNRU5ULCBuYW1lIFZBUkNIQVIoMzIpIFVOSVFVRSwgcGFzc3dvcmQgVkFSQ0hBUig1MTIpLCBsYXN0X2xvZ2luIElOVEVHRVIpJwIGFzsVAQBpbmRleHNxbGl0ZV9hdXRvaW5kZXhfYXV0aF8xYXV0aAMAAAAIAAAAAAAAAAIAAAAAPh/biaOj6AfW1JJ2xRnYbg0AAAAAAgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAwAAAAA+H9uJo6PoBy5pbxBtxbGKCgAAAAACAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAEAAAABD4f24mjo+gHYiQAn1pWrEsNAAAAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAEAAAAAPh/biaOj6AdaKf7VvE82olNRTGl0ZSBmb3JtYXQgMwACAAICAEAgIAAAAAIAAAAHAAAAAAAAAAAAAAACAAAABAAAAAAAAAAAAAAAAQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAgAudokFAAAAAAIAAAAAAAcAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABQAAAAA+H9uJo6PoB6sxKTEJODimDQAAAAACAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAGAAAAAD4f24mjo+gH8hVqrhN2en8KAAAAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAcAAAAHPh/biaOj6AfKxPqecuJf2A0B+AAFAB8AATsBzwDpAB8AqgAAAAAAAAAAAAAAAACBCAQHFysrAYFHdGFibGV1c2VyX3ByaXZpbGVnZXN1c2VyX3ByaXZpbGVnZXMFQ1JFQVRFIFRBQkxFIHVzZXJfcHJpdmlsZWdlcyAoaWQgSU5URUdFUiwgcHJpdmlsZWdlIFZBUkNIQVIoMzIpLCBQUklNQVJZIEtFWSAoaWQsIHByaXZpbGVnZSkpPQUGF1ErAQBpbmRleHNxbGl0ZV9hdXRvaW5kZXhfdXNlcl9wcml2aWxlZ2VzXzF1c2VyX3ByaXZpbGVnZXMGUAMGFysrAVl0YWJsZXNxbGl0ZV9zZXF1ZW5jZXNxbGl0ZV9zZXF1ZW5jZQRDUkVBVEUgVEFCTEUgc3FsaXRlX3NlcXVlbmNlKG5hbWUsc2VxKYERAQcXFRUBggV0YWJsZWF1dGhhdXRoAkNSRUFURSBUQUJMRSBhdXRoIChpZCBJTlRFR0VSIFBSSU1BUlkgS0VZIEFVVE9JTkNSRU1FTlQsIG5hbWUgVkFSQ0hBUigzMikgVU5JUVVFLCBwYXNzd29yZCBWQVJDSEFSKDUxMiksIGxhc3RfbG9naW4gSU5URUdFUiknAgYXOxUBAGluZGV4c3FsaXRlX2F1dG9pbmRleF9hdXRoXzFhdXRoAwAAAAgAAAAAAAAAAgAAAAA+H9uJo6PoB5eFOnfaOSFgDQAAAAEB7wAB7wAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAADwEFAB0PAXdhbGFsaWNlaCoAAAADAAAAAD4f24mjo+gHFqSaby3qx3EKAAAAAQH0AAH0AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAsDHQl3YWxhbGljZQAAAAQAAAAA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"

func luantiTestAccounts(t *testing.T, root string) {
	t.Helper()
	passwd := filepath.Join(root, "passwd")
	group := filepath.Join(root, "group")
	if err := os.WriteFile(passwd, []byte(
		"root:x:0:0:root:/root:/bin/sh\n"+
			"luanti:x:1000:1000:Luanti:/home/luanti:/bin/sh\n"+
			"badroot:x:1001:1001:Bad:/home/bad:/bin/sh\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(group, []byte(
		"root:x:0:badroot\nluanti:x:1000:\nbadroot:x:1001:\nextra:x:1002:luanti\n"), 0644); err != nil {
		t.Fatal(err)
	}
	oldPasswd, oldGroup := luantiPasswdPath, luantiGroupPath
	luantiPasswdPath, luantiGroupPath = passwd, group
	t.Cleanup(func() { luantiPasswdPath, luantiGroupPath = oldPasswd, oldGroup })
}

type luantiFixture struct {
	root    string
	paths   map[string]string
	manager *luantiManager
}

func newLuantiFixture(t *testing.T) *luantiFixture {
	t.Helper()
	root := t.TempDir()
	luantiTestAccounts(t, root)
	paths := map[string]string{
		"binary_path": filepath.Join(root, "bin", "luantiserver"),
		"config_path": filepath.Join(root, "config", "minetest.conf"),
		"games_path":  filepath.Join(root, "games"),
		"worlds_path": filepath.Join(root, "worlds"),
		"mods_path":   filepath.Join(root, "mods"),
		"skins_path":  filepath.Join(root, "skins"),
		"user_path":   filepath.Join(root, "userdata"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"games_path", "worlds_path", "mods_path", "skins_path"} {
		if err := os.MkdirAll(paths[key], 0755); err != nil {
			t.Fatal(err)
		}
	}
	game := filepath.Join(paths["games_path"], "default")
	if err := os.MkdirAll(game, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(game, "game.conf"), []byte("title = Default Game\n"), 0644); err != nil {
		t.Fatal(err)
	}
	manager := newLuantiManager(filepath.Join(root, "state"), filepath.Join(root, "etc", "luanti.json"), false)
	values := map[string]any{}
	for key, value := range paths {
		values[key] = value
	}
	if _, err := manager.updatePaths(values); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.createWorld("main", "default"); err != nil {
		t.Fatal(err)
	}
	return &luantiFixture{root: root, paths: paths, manager: manager}
}

func (f *luantiFixture) worldFile(name string) string {
	return filepath.Join(f.paths["worlds_path"], "main", name)
}

func TestLuantiValidPort(t *testing.T) {
	for _, value := range []any{json.Number("30000"), "30000", json.Number("30000.0"), json.Number("1"), json.Number("65535")} {
		if _, err := luantiValidPort(value); err != nil {
			t.Errorf("valid_port(%v) rejected: %v", value, err)
		}
	}
	for _, value := range []any{json.Number("30000.5"), "30000.5", "abc", "", json.Number("0"), json.Number("65536"), json.Number("-1"), true, nil, []any{30000}} {
		if _, err := luantiValidPort(value); err == nil {
			t.Errorf("valid_port(%v) accepted", value)
		}
	}
}

func TestLuantiDefaultsAndMigration(t *testing.T) {
	root := t.TempDir()
	manager := newLuantiManager(filepath.Join(root, "state"), filepath.Join(root, "luanti.json"), false)
	expected := map[string]string{
		"binary_path": "/ffp/bin/luantiserver",
		"config_path": "/ffp/etc/luanti/minetest.conf",
		"games_path":  "/ffp/home/root/.minetest/games",
		"worlds_path": "/ffp/home/root/.minetest/worlds",
		"mods_path":   "/ffp/home/root/.minetest/mods",
		"skins_path":  "/ffp/home/root/.minetest/skins",
		"user_path":   "/ffp/home/root/.minetest",
	}
	for field, want := range expected {
		if got := manager.prefs.pathField(field); got != want {
			t.Errorf("default %s = %q, want %q", field, got, want)
		}
	}

	legacy := filepath.Join(root, "legacy.json")
	if err := os.WriteFile(legacy, []byte(`{
		"binary_path": "/ffp/bin/minetestserver",
		"config_path": "/ffp/etc/minetest.conf",
		"games_path": "/ffp/share/luanti/games",
		"worlds_path": "/ffp/var/luanti/worlds",
		"mods_path": "/ffp/share/luanti/mods",
		"skins_path": "/ffp/share/luanti/skins",
		"user_path": "/ffp/var/luanti/user"
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	migrated := newLuantiManager(filepath.Join(root, "state2"), legacy, false)
	for field, want := range expected {
		if got := migrated.prefs.pathField(field); got != want {
			t.Errorf("migrated %s = %q, want %q", field, got, want)
		}
	}
	if migrated.prefs.SelectedWorld != "" || migrated.prefs.RunAsUser != "" {
		t.Error("migration must not invent world or account")
	}

	previous := filepath.Join(root, "previous.json")
	if err := os.WriteFile(previous, []byte(`{
		"path_defaults_version": 2,
		"binary_path": "/ffp/bin/luantiserver",
		"config_path": "/ffp/etc/luanti/minetest.conf",
		"games_path": "/ffp/home/root/.minetest/games",
		"worlds_path": "/ffp/home/root/.minetest/worlds",
		"mods_path": "/ffp/home/root/.minetest/mods",
		"skins_path": "/ffp/home/root/.minetest/skins",
		"user_path": "/ffp/home/root/.minetest/data"
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	upgraded := newLuantiManager(filepath.Join(root, "state3"), previous, false)
	if upgraded.prefs.UserPath != "/ffp/home/root/.minetest" || upgraded.prefs.PathDefaultsVersion != 3 {
		t.Errorf("version 2 migration failed: %+v", upgraded.prefs)
	}

	// A custom games path blocks the user-root migration, like Python.
	custom := filepath.Join(root, "custom.json")
	customGames := filepath.Join(root, "mygames")
	if err := os.WriteFile(custom, []byte(`{
		"games_path": `+strconv.Quote(customGames)+`,
		"worlds_path": "/ffp/var/luanti/worlds",
		"mods_path": "/ffp/share/luanti/mods",
		"skins_path": "/ffp/share/luanti/skins",
		"user_path": "/ffp/var/luanti/user"
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	kept := newLuantiManager(filepath.Join(root, "state4"), custom, false)
	if kept.prefs.GamesPath != customGames {
		t.Errorf("custom games path overwritten: %q", kept.prefs.GamesPath)
	}
	if kept.prefs.WorldsPath != "/ffp/home/root/.minetest/worlds" {
		t.Errorf("legacy worlds path not migrated: %q", kept.prefs.WorldsPath)
	}
	if kept.prefs.UserPath != "/ffp/var/luanti/user" {
		t.Errorf("user path migrated despite custom layout: %q", kept.prefs.UserPath)
	}
}

func TestLuantiPathsOnlyAndOverlapRules(t *testing.T) {
	fixture := newLuantiFixture(t)
	manager := fixture.manager

	userRoot := filepath.Join(fixture.root, ".minetest")
	for _, child := range []string{"games", "worlds", "mods", "skins"} {
		if err := os.MkdirAll(filepath.Join(userRoot, child), 0755); err != nil {
			t.Fatal(err)
		}
	}
	values := map[string]any{
		"games_path":  filepath.Join(userRoot, "games"),
		"worlds_path": filepath.Join(userRoot, "worlds"),
		"mods_path":   filepath.Join(userRoot, "mods"),
		"skins_path":  filepath.Join(userRoot, "skins"),
		"user_path":   userRoot,
	}
	if _, err := manager.updatePathsOnly(values); err != nil {
		t.Fatalf(".minetest root layout rejected: %v", err)
	}
	nested := map[string]any{"worlds_path": filepath.Join(userRoot, "worlds", "nested")}
	if _, err := manager.updatePathsOnly(nested); err == nil ||
		!strings.Contains(err.Error(), "data paths may not overlap") {
		t.Fatalf("nested category accepted: %v", err)
	}

	// Symlinked category alias inside .minetest must be rejected.
	aliasRoot := filepath.Join(fixture.root, "alias", ".minetest")
	if err := os.MkdirAll(filepath.Join(aliasRoot, "games"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(aliasRoot, "games"), filepath.Join(aliasRoot, "mods")); err != nil {
		t.Fatal(err)
	}
	aliasValues := map[string]any{
		"games_path":  filepath.Join(aliasRoot, "games"),
		"worlds_path": filepath.Join(aliasRoot, "worlds"),
		"mods_path":   filepath.Join(aliasRoot, "mods"),
		"skins_path":  filepath.Join(aliasRoot, "skins"),
		"user_path":   aliasRoot,
	}
	if _, err := manager.updatePathsOnly(aliasValues); err == nil ||
		!strings.Contains(err.Error(), "data paths may not overlap") {
		t.Fatalf("symlink alias accepted: %v", err)
	}

	// A non-.minetest user root may not contain the categories.
	otherRoot := filepath.Join(fixture.root, "minetest-data")
	otherValues := map[string]any{
		"games_path":  filepath.Join(otherRoot, "games"),
		"worlds_path": filepath.Join(otherRoot, "worlds"),
		"mods_path":   filepath.Join(otherRoot, "mods"),
		"skins_path":  filepath.Join(otherRoot, "skins"),
		"user_path":   otherRoot,
	}
	if _, err := manager.updatePathsOnly(otherValues); err == nil ||
		!strings.Contains(err.Error(), "data paths may not overlap") {
		t.Fatalf("unrelated user root accepted: %v", err)
	}

	// Path-only save persists without world/account and reloads identically.
	prefsPath := filepath.Join(fixture.root, "path-only", "luanti.json")
	fresh := newLuantiManager(filepath.Join(fixture.root, "path-only-state"), prefsPath, false)
	pathValues := map[string]any{}
	for key, value := range fixture.paths {
		pathValues[key] = value
	}
	result, err := fresh.updatePathsOnly(pathValues)
	if err != nil {
		t.Fatal(err)
	}
	if result["selected_world"] != "" || result["run_as_user"] != "" {
		t.Fatalf("path-only save invented selection: %v", result)
	}
	reloaded := newLuantiManager(filepath.Join(fixture.root, "path-only-state"), prefsPath, false)
	for key, value := range fixture.paths {
		if reloaded.prefs.pathField(key) != value {
			t.Errorf("reloaded %s = %q, want %q", key, reloaded.prefs.pathField(key), value)
		}
	}

	// Failed persist keeps memory preferences unchanged.
	before := fresh.prefs
	blocked := filepath.Join(fixture.root, "blocked.json")
	if err := os.MkdirAll(blocked, 0755); err != nil {
		t.Fatal(err)
	}
	fresh.prefsPath = blocked
	if _, err := fresh.updatePathsOnly(map[string]any{"binary_path": filepath.Join(fixture.root, "other", "luantiserver")}); err == nil {
		t.Fatal("persist onto a directory accepted")
	}
	if fresh.prefs != before {
		t.Fatal("failed persist changed in-memory preferences")
	}
}

func TestLuantiSymlinkedHomeAndStateAlias(t *testing.T) {
	fixture := newLuantiFixture(t)
	homeTarget := filepath.Join(fixture.root, "home-target")
	if err := os.MkdirAll(homeTarget, 0755); err != nil {
		t.Fatal(err)
	}
	homeAlias := filepath.Join(fixture.root, "home-alias")
	if err := os.Symlink(homeTarget, homeAlias); err != nil {
		t.Fatal(err)
	}
	gamesPath := filepath.Join(homeAlias, ".minetest", "games")
	if _, err := fixture.manager.updatePaths(map[string]any{"games_path": gamesPath}); err != nil {
		t.Fatalf("symlinked home path rejected: %v", err)
	}
	stateAlias := filepath.Join(fixture.root, "state-alias")
	if err := os.Symlink(fixture.manager.stateRoot, stateAlias); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.validatePath(filepath.Join(stateAlias, "luanti", "outside"), true); err == nil ||
		!strings.Contains(err.Error(), "internal state") {
		t.Fatalf("state alias accepted: %v", err)
	}
}

func TestLuantiWorldsGamesAndMods(t *testing.T) {
	fixture := newLuantiFixture(t)
	manager := fixture.manager
	sentinel := fixture.worldFile("preserve-me.txt")
	if err := os.WriteFile(sentinel, []byte("existing world data"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.createWorld("main", "default"); err == nil {
		t.Fatal("createWorld overwrote an existing world")
	}
	if data, _ := os.ReadFile(sentinel); string(data) != "existing world data" {
		t.Fatal("existing world data changed")
	}

	// Renamed game folder, ignored id field, aliases canonicalise.
	renamed := filepath.Join(fixture.paths["games_path"], "renamed_game")
	if err := os.MkdirAll(renamed, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(renamed, "game.conf"),
		[]byte("title = Renamed Game\nid = ignored_custom_id\naliases = old_name, old_game\n"), 0644); err != nil {
		t.Fatal(err)
	}
	games, err := manager.listCategory("games")
	if err != nil {
		t.Fatal(err)
	}
	var renamedEntry map[string]any
	for _, item := range games {
		if item.(map[string]any)["name"] == "renamed_game" {
			renamedEntry = item.(map[string]any)
		}
	}
	if renamedEntry == nil || renamedEntry["gameid"] != "renamed" {
		t.Fatalf("renamed game entry wrong: %v", renamedEntry)
	}
	aliases := renamedEntry["aliases"].([]string)
	if len(aliases) != 2 || aliases[0] != "old_name" || aliases[1] != "old" {
		t.Fatalf("aliases wrong: %v", aliases)
	}
	created, err := manager.createWorld("renamed-world", "renamed_game")
	if err != nil || created["gameid"] != "renamed" {
		t.Fatalf("createWorld canonicalisation: %v %v", created, err)
	}
	changed, err := manager.setWorldGame("main", "old_name")
	if err != nil || changed["gameid"] != "renamed" {
		t.Fatalf("setWorldGame alias: %v %v", changed, err)
	}
	if manager.worldGameIDLocked("main") != "renamed" {
		t.Fatal("world.mt gameid not canonical")
	}

	// Duplicate normalised IDs fail closed.
	for _, folder := range []string{"collision", "collision_game"} {
		dir := filepath.Join(fixture.paths["games_path"], folder)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "game.conf"), []byte("title = Collision\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := manager.resolveGameLocked("collision"); err == nil ||
		!strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("duplicate game IDs accepted: %v", err)
	}

	// Mod enabled state from world.mt load_mod_*.
	modPath := filepath.Join(fixture.paths["mods_path"], "example")
	if err := os.MkdirAll(modPath, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modPath, "mod.conf"), []byte("name = Example Mod\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.updatePaths(map[string]any{"selected_world": "main"}); err != nil {
		t.Fatal(err)
	}
	mods, err := manager.listCategory("mods")
	if err != nil || len(mods) != 1 {
		t.Fatalf("mods list: %v %v", mods, err)
	}
	entry := mods[0].(map[string]any)
	if entry["title"] != "Example Mod" || entry["enabled"] != false {
		t.Fatalf("mod entry wrong: %v", entry)
	}
	if _, err := manager.toggleMod("example", true); err != nil {
		t.Fatal(err)
	}
	mods, _ = manager.listCategory("mods")
	if mods[0].(map[string]any)["enabled"] != true {
		t.Fatal("toggleMod did not enable the mod")
	}
	if _, err := manager.toggleMod("missing", true); err == nil {
		t.Fatal("toggleMod accepted a missing mod")
	}
	if _, err := manager.updatePaths(map[string]any{"selected_world": ""}); err != nil {
		t.Fatal(err)
	}
	mods, _ = manager.listCategory("mods")
	if mods[0].(map[string]any)["enabled"] != nil {
		t.Fatal("mod enabled must be unknown without a selected world")
	}
}

func TestLuantiReportedNASLayout(t *testing.T) {
	fixture := newLuantiFixture(t)
	manager := fixture.manager
	if err := os.RemoveAll(filepath.Join(fixture.paths["games_path"], "default")); err != nil {
		t.Fatal(err)
	}
	for folder, title := range map[string]string{"devtest": "Development Test", "minetest_game": "Minetest Game"} {
		dir := filepath.Join(fixture.paths["games_path"], folder)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "game.conf"), []byte("title = "+title+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for name, gameID := range map[string]string{
		"p": "minetest", "server": "minetest", "t": "extra_ordinance", "world": "minetest", "worldmods": "",
	} {
		dir := filepath.Join(fixture.paths["worlds_path"], name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		text := "world_name = " + name + "\n"
		if gameID != "" {
			text += "gameid = " + gameID + "\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "world.mt"), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	games, err := manager.listCategory("games")
	if err != nil {
		t.Fatal(err)
	}
	gameIDs := map[string]any{}
	for _, item := range games {
		entry := item.(map[string]any)
		gameIDs[entry["name"].(string)] = entry["gameid"]
	}
	if gameIDs["devtest"] != "devtest" || gameIDs["minetest_game"] != "minetest" {
		t.Fatalf("game IDs wrong: %v", gameIDs)
	}
	worlds, err := manager.listCategory("worlds")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]any{}
	for _, item := range worlds {
		entry := item.(map[string]any)
		byName[entry["name"].(string)] = entry
	}
	for _, name := range []string{"p", "server", "world"} {
		if byName[name]["gameid"] != "minetest" || byName[name]["resolved_gameid"] != "minetest" {
			t.Errorf("world %s resolution wrong: %v", name, byName[name])
		}
	}
	if byName["t"]["resolved_gameid"] != "" || byName["worldmods"]["gameid"] != "" {
		t.Errorf("unresolved worlds wrong: %v %v", byName["t"], byName["worldmods"])
	}
	game, err := manager.resolveGameLocked("minetest")
	if err != nil || game.name != "minetest_game" {
		t.Fatalf("resolve minetest: %v %v", game, err)
	}
	if _, err := manager.resolveGameLocked("extra_ordinance"); err == nil {
		t.Fatal("uninstalled game resolved")
	}
}

func TestLuantiConfigMaskingAndSecurity(t *testing.T) {
	fixture := newLuantiFixture(t)
	manager := fixture.manager
	backups := 0
	manager.backupFn = func(path, label string) error { backups++; return nil }
	secret := "dummy-secret-value"
	content := "server_name = Test\napi_key = " + secret + "\nport = 1111\nbind_address = 127.0.0.1\n"
	if _, err := manager.saveConfig(content, json.Number("30001"), ""); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(fixture.paths["config_path"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "port = 30001") || strings.Contains(string(saved), "port = 1111") {
		t.Fatalf("port line not replaced:\n%s", saved)
	}
	read, err := manager.readConfig()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read["content"].(string), secret) {
		t.Fatal("readConfig leaked a secret value")
	}
	if !strings.Contains(read["content"].(string), "api_key = ********") || read["has_secrets"] != true {
		t.Fatalf("masking wrong: %v", read)
	}
	if read["port"] != 30001 {
		t.Fatalf("config port wrong: %v", read["port"])
	}
	// Saving the masked text preserves the stored secret.
	if _, err := manager.saveConfig(read["content"], json.Number("30002"), ""); err != nil {
		t.Fatal(err)
	}
	saved, _ = os.ReadFile(fixture.paths["config_path"])
	if !strings.Contains(string(saved), secret) {
		t.Fatal("masked save lost the stored secret")
	}
	if backups != 1 {
		t.Fatalf("backup callback calls = %d, want 1 (only when file existed)", backups)
	}
	// A masked secret without an existing value is rejected.
	fresh := newLuantiFixture(t)
	if _, err := fresh.manager.saveConfig("password = ********\n", json.Number("30000"), ""); err == nil {
		t.Fatal("masked secret without existing value accepted")
	}
	if _, err := manager.saveConfig("secure.enable_security = false\n", json.Number("30000"), ""); err == nil ||
		!strings.Contains(err.Error(), "mod security may not be disabled") {
		t.Fatalf("disabling mod security accepted: %v", err)
	}
	if _, err := manager.saveConfig("secure.enable_security = true\n", json.Number("30000"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.saveConfig("", json.Number("30000.5"), ""); err == nil {
		t.Fatal("decimal port accepted")
	}
	if _, err := manager.saveConfig("", json.Number("30000"), "not-an-ip"); err == nil {
		t.Fatal("invalid bind address accepted")
	}
}

func (f *luantiFixture) setAuthFile(t *testing.T, rows string) {
	t.Helper()
	if err := os.WriteFile(f.worldFile("world.mt"), []byte("gameid = default\nauth_backend = files\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.worldFile("auth.txt"), []byte(rows), 0644); err != nil {
		t.Fatal(err)
	}
}

func (f *luantiFixture) setAuthSQLite(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(f.worldFile("world.mt"), []byte("gameid = default\nauth_backend = sqlite3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(luantiAuthFixtureB64)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.worldFile("auth.sqlite"), data, 0644); err != nil {
		t.Fatal(err)
	}
}

func luantiPlayerNames(t *testing.T, manager *luantiManager) []string {
	t.Helper()
	result, err := manager.playerList()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, player := range result["players"].([]any) {
		names = append(names, player.(map[string]any)["name"].(string))
	}
	return names
}

func TestLuantiFilesAuth(t *testing.T) {
	fixture := newLuantiFixture(t)
	fixture.setAuthFile(t, "alice:hash:interact,shout\n")
	result, err := fixture.manager.playerAdd("bob")
	if err != nil || result["password_set"] != false {
		t.Fatalf("playerAdd: %v %v", result, err)
	}
	if names := luantiPlayerNames(t, fixture.manager); strings.Join(names, ",") != "alice,bob" {
		t.Fatalf("players wrong: %v", names)
	}
	listed, _ := fixture.manager.playerList()
	alice := listed["players"].([]any)[0].(map[string]any)
	if alice["password_set"] != true {
		t.Fatal("alice password_set wrong")
	}
	if _, err := fixture.manager.playerAdd("bob"); err == nil {
		t.Fatal("duplicate player accepted")
	}
	if _, err := fixture.manager.playerAdd("../bad"); err == nil {
		t.Fatal("invalid player name accepted")
	}
	deleted, err := fixture.manager.playerDelete("alice")
	if err != nil || deleted["deleted"] != true {
		t.Fatalf("playerDelete: %v %v", deleted, err)
	}
	if names := luantiPlayerNames(t, fixture.manager); strings.Join(names, ",") != "bob" {
		t.Fatalf("players after delete wrong: %v", names)
	}
	authText, _ := os.ReadFile(fixture.worldFile("auth.txt"))
	if strings.Contains(string(authText), "alice:") {
		t.Fatal("deleted player remains in auth.txt")
	}
	backups, err := fixture.manager.listBackups()
	if err != nil || len(backups) == 0 {
		t.Fatalf("player changes must create world backups: %v %v", backups, err)
	}
	if _, err := fixture.manager.playerDelete("alice"); err == nil {
		t.Fatal("deleting a missing player accepted")
	}
}

func TestLuantiSQLiteAuth(t *testing.T) {
	fixture := newLuantiFixture(t)
	fixture.setAuthSQLite(t)
	listed, err := fixture.manager.playerList()
	if err != nil {
		t.Fatal(err)
	}
	if listed["backend"] != "sqlite3" {
		t.Fatalf("backend wrong: %v", listed["backend"])
	}
	players := listed["players"].([]any)
	if len(players) != 41 {
		t.Fatalf("player count = %d, want 41", len(players))
	}
	alice := players[0].(map[string]any)
	if alice["name"] != "alice" || alice["password_set"] != true || alice["last_login"] != int64(1234) {
		t.Fatalf("alice row wrong: %v", alice)
	}
	if _, present := alice["password"]; present {
		t.Fatal("password hash exposed in player list")
	}
	privileges := alice["privileges"].([]string)
	if strings.Join(privileges, ",") != "interact,shout" {
		t.Fatalf("privileges wrong: %v", privileges)
	}
	if _, err := fixture.manager.playerAdd("alice"); err == nil {
		t.Fatal("duplicate SQLite player accepted")
	}
	if _, err := fixture.manager.playerAdd("bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.playerDelete("bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.playerDelete("alice"); err != nil {
		t.Fatal(err)
	}
	names := luantiPlayerNames(t, fixture.manager)
	if len(names) != 40 || names[0] != "player00" {
		t.Fatalf("players after SQLite edits wrong: %v", names)
	}
	backups, err := fixture.manager.listBackups()
	if err != nil || len(backups) < 3 {
		t.Fatalf("SQLite player changes must create backups: %v %v", backups, err)
	}
	// Independent verification with the real SQLite engine when available.
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available for SQLite verification")
	}
	script := "import sqlite3,sys\n" +
		"db=sqlite3.connect(sys.argv[1])\n" +
		"print(db.execute('PRAGMA integrity_check').fetchone()[0])\n" +
		"print(db.execute('SELECT count(*) FROM auth').fetchone()[0])\n" +
		"print(db.execute(\"SELECT count(*) FROM user_privileges WHERE id=1\").fetchone()[0])\n" +
		"print(db.execute(\"SELECT name FROM auth WHERE name='player39'\").fetchone()[0])\n" +
		"db.execute(\"INSERT INTO auth(name,password,last_login) VALUES ('carol','',0)\")\n" +
		"db.commit()\n" +
		"print(db.execute(\"SELECT id FROM auth WHERE name='carol'\").fetchone()[0])\n"
	output, err := exec.Command(python, "-c", script, fixture.worldFile("auth.sqlite")).CombinedOutput()
	if err != nil {
		t.Fatalf("python sqlite verification failed: %v\n%s", err, output)
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) != 5 || lines[0] != "ok" || lines[1] != "40" || lines[2] != "0" || lines[3] != "player39" {
		t.Fatalf("unexpected SQLite verification output:\n%s", output)
	}
	// AUTOINCREMENT sequence must continue past the deleted alice/bob ids.
	carolID, err := strconv.Atoi(lines[4])
	if err != nil || carolID <= 42 {
		t.Fatalf("autoincrement sequence not preserved, carol id = %q", lines[4])
	}
}

func TestLuantiSQLiteWALReadAndWriteRefusal(t *testing.T) {
	fixture := newLuantiFixture(t)
	if err := os.WriteFile(fixture.worldFile("world.mt"), []byte("gameid = default\nauth_backend = sqlite3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	main, err := base64.StdEncoding.DecodeString(luantiWALMainB64)
	if err != nil {
		t.Fatal(err)
	}
	wal, err := base64.StdEncoding.DecodeString(luantiWALWalB64)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.worldFile("auth.sqlite"), main, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.worldFile("auth.sqlite-wal"), wal, 0644); err != nil {
		t.Fatal(err)
	}
	listed, err := fixture.manager.playerList()
	if err != nil {
		t.Fatal(err)
	}
	players := listed["players"].([]any)
	if len(players) != 1 || players[0].(map[string]any)["name"] != "walalice" {
		t.Fatalf("WAL overlay list wrong: %v", players)
	}
	if _, err := fixture.manager.playerAdd("bob"); err == nil ||
		!strings.Contains(err.Error(), "WAL") {
		t.Fatalf("WAL write not refused: %v", err)
	}
	afterMain, _ := os.ReadFile(fixture.worldFile("auth.sqlite"))
	afterWAL, _ := os.ReadFile(fixture.worldFile("auth.sqlite-wal"))
	if !bytes.Equal(afterMain, main) || !bytes.Equal(afterWAL, wal) {
		t.Fatal("refused WAL write mutated the database")
	}
}

func luantiMakeTarGz(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	writer := tar.NewWriter(gz)
	for name, content := range entries {
		if strings.HasSuffix(name, "/") {
			if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLuantiImportArchive(t *testing.T) {
	fixture := newLuantiFixture(t)
	manager := fixture.manager

	unsafe := filepath.Join(fixture.root, "unsafe.tar.gz")
	luantiMakeTarGz(t, unsafe, map[string]string{"../escaped": "bad"})
	if _, err := manager.importArchive("mods", "evil", unsafe); err == nil ||
		!strings.Contains(err.Error(), "unsafe path") {
		t.Fatalf("traversal archive accepted: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fixture.paths["mods_path"], "evil")); !os.IsNotExist(err) {
		t.Fatal("traversal import left a target")
	}
	if _, err := os.Lstat(filepath.Join(fixture.root, "escaped")); !os.IsNotExist(err) {
		t.Fatal("traversal import escaped the category root")
	}

	worldArchive := filepath.Join(fixture.root, "world.tar.gz")
	luantiMakeTarGz(t, worldArchive, map[string]string{"main/world.mt": "gameid = default\n"})
	sentinel := fixture.worldFile("preserve-me.txt")
	if err := os.WriteFile(sentinel, []byte("existing world data"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.importArchive("worlds", "main", worldArchive); err == nil {
		t.Fatal("import overwrote an existing world")
	}
	if data, _ := os.ReadFile(sentinel); string(data) != "existing world data" {
		t.Fatal("existing world changed by refused import")
	}

	// Zip with exactly one top-level directory installs under the chosen name.
	zipPath := filepath.Join(fixture.root, "mod.zip")
	zipFile, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zipWriter := zip.NewWriter(zipFile)
	for name, content := range map[string]string{
		"coolmod/mod.conf": "name = Cool Mod\n",
		"coolmod/init.lua": "-- code\n",
	} {
		writer, err := zipWriter.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipFile.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := manager.importArchive("mods", "coolmod", zipPath)
	if err != nil || result["installed"] != true {
		t.Fatalf("zip import: %v %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(fixture.paths["mods_path"], "coolmod", "mod.conf")); err != nil {
		t.Fatal("imported mod files missing")
	}

	// Two top-level directories and a symlink member are rejected.
	twoRoots := filepath.Join(fixture.root, "two.tar.gz")
	luantiMakeTarGz(t, twoRoots, map[string]string{"a/file": "1", "b/file": "2"})
	if _, err := manager.importArchive("mods", "two", twoRoots); err == nil ||
		!strings.Contains(err.Error(), "exactly one top-level directory") {
		t.Fatalf("two-root archive accepted: %v", err)
	}
	linkArchive := filepath.Join(fixture.root, "link.tar.gz")
	f, err := os.Create(linkArchive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tarWriter := tar.NewWriter(gz)
	if err := tarWriter.WriteHeader(&tar.Header{Name: "linkmod/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}); err != nil {
		t.Fatal(err)
	}
	_ = tarWriter.Close()
	_ = gz.Close()
	_ = f.Close()
	if _, err := manager.importArchive("mods", "linkmod", linkArchive); err == nil ||
		!strings.Contains(err.Error(), "links and special files") {
		t.Fatalf("symlink archive accepted: %v", err)
	}
	if _, err := manager.importArchive("userdata", "anything", zipPath); err == nil {
		t.Fatal("userdata import accepted")
	}

	// Entry-count limit.
	manyPath := filepath.Join(fixture.root, "many.zip")
	manyFile, err := os.Create(manyPath)
	if err != nil {
		t.Fatal(err)
	}
	manyWriter := zip.NewWriter(manyFile)
	for i := 0; i <= luantiMaxArchiveFiles; i++ {
		writer, err := manyWriter.Create("bulk/file" + strconv.Itoa(i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	if err := manyWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := manyFile.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.importArchive("mods", "bulk", manyPath); err == nil ||
		!strings.Contains(err.Error(), "5,000-entry limit") {
		t.Fatalf("oversized entry count accepted: %v", err)
	}

	// Member and archive size limits are enforced from declared sizes.
	extractor := &luantiExtractor{root: fixture.root}
	if err := extractor.writeFile("big/file", strings.NewReader(""), luantiMaxArchiveMember+1, 0644); err == nil ||
		!strings.Contains(err.Error(), "member exceeds size limits") {
		t.Fatalf("oversized member accepted: %v", err)
	}
	sparse := filepath.Join(fixture.root, "sparse.tar.gz")
	sparseFile, err := os.Create(sparse)
	if err != nil {
		t.Fatal(err)
	}
	if err := sparseFile.Truncate(luantiMaxArchiveBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = sparseFile.Close()
	if _, err := manager.importArchive("mods", "sparse", sparse); err == nil ||
		!strings.Contains(err.Error(), "512 MiB") {
		t.Fatalf("oversized archive accepted: %v", err)
	}
}

func TestLuantiBackupAndDelete(t *testing.T) {
	fixture := newLuantiFixture(t)
	manager := fixture.manager
	backup, err := manager.backupItem("worlds", "main")
	if err != nil {
		t.Fatal(err)
	}
	if backup["entries"].(int) < 1 || backup["archive_bytes"].(int64) <= 0 {
		t.Fatalf("backup result wrong: %v", backup)
	}
	path, err := manager.backupPath(backup["name"].(string))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(gz)
	found := false
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == "main/world.mt" {
			found = true
		}
	}
	_ = f.Close()
	if !found {
		t.Fatal("backup does not contain main/world.mt")
	}
	if _, err := manager.backupPath("../escape.tar.gz"); err == nil {
		t.Fatal("backup path traversal accepted")
	}
	if _, err := manager.deleteItem("worlds", "main"); err == nil ||
		!strings.Contains(err.Error(), "different world") {
		t.Fatalf("selected world deletion accepted: %v", err)
	}
	modPath := filepath.Join(fixture.paths["mods_path"], "example")
	if err := os.MkdirAll(modPath, 0755); err != nil {
		t.Fatal(err)
	}
	deleted, err := manager.deleteItem("mods", "example")
	if err != nil || deleted["deleted"] != "example" {
		t.Fatalf("deleteItem: %v %v", deleted, err)
	}
	if _, err := os.Lstat(modPath); !os.IsNotExist(err) {
		t.Fatal("deleted mod still exists")
	}
	if deleted["backup"].(map[string]any)["name"] == "" {
		t.Fatal("delete did not create a backup")
	}
	if _, err := manager.deleteItem("userdata", "example"); err == nil {
		t.Fatal("userdata deletion accepted")
	}
	// Userdata files can be backed up.
	if err := os.MkdirAll(fixture.paths["user_path"], 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.paths["user_path"], "notes.txt"), []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.backupItem("userdata", "notes.txt"); err != nil {
		t.Fatalf("userdata file backup: %v", err)
	}
}

func TestLuantiReadmeAndAccounts(t *testing.T) {
	fixture := newLuantiFixture(t)
	game := filepath.Join(fixture.paths["games_path"], "default")
	if err := os.WriteFile(filepath.Join(game, "REDADME.md"), []byte("# title\n<script>alert(1)</script>\n"), 0644); err != nil {
		t.Fatal(err)
	}
	result, err := fixture.manager.readReadme("games", "default")
	if err != nil || result["filename"] != "REDADME.md" ||
		!strings.Contains(result["content"].(string), "<script>") {
		t.Fatalf("readme typo file: %v %v", result, err)
	}
	if err := os.Remove(filepath.Join(game, "REDADME.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(game, "README.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.readReadme("games", "default"); err == nil {
		t.Fatal("symlinked README accepted")
	}

	entry, groups, err := luantiAccountEntry("root")
	if err != nil || entry.uid != 0 || !groups[0] {
		t.Fatalf("root account: %v %v %v", entry, groups, err)
	}
	if _, _, err := luantiAccountEntry("user_that_does_not_exist_87233"); err == nil {
		t.Fatal("missing account accepted")
	}
	if _, _, err := luantiAccountEntry("badroot"); err == nil ||
		!strings.Contains(err.Error(), "root group") {
		t.Fatalf("root-group member accepted: %v", err)
	}
	inaccessible := filepath.Join(fixture.root, "root-readable-only")
	if err := os.WriteFile(inaccessible, []byte("content"), 0000); err != nil {
		t.Fatal(err)
	}
	if err := luantiAccountAccess(inaccessible, entry, groups, 0x6); err != nil {
		t.Fatalf("root access check failed: %v", err)
	}
	luantiEntry, luantiGroups, err := luantiAccountEntry("luanti")
	if err != nil {
		t.Fatal(err)
	}
	if err := luantiAccountAccess(inaccessible, luantiEntry, luantiGroups, 0x4); err == nil {
		t.Fatal("non-root access to 0000 file accepted")
	}
	users, err := fixture.manager.runAsUsersLocked()
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, user := range users {
		names = append(names, user.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "luanti,root" {
		t.Fatalf("run-as users wrong: %v", names)
	}
}

func TestLuantiStartStopAsSelectedAccount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("dropping privileges to the service account requires root")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("cc not available for the fake server binary")
	}
	fixture := newLuantiFixture(t)
	source := filepath.Join(fixture.root, "fake.c")
	if err := os.WriteFile(source, []byte(
		"#include <signal.h>\n#include <stdio.h>\n#include <stdlib.h>\n#include <unistd.h>\n"+
			"static void stop(int s){_exit(0);}\n"+
			"int main(int argc,char**argv){signal(SIGINT,stop);signal(SIGTERM,stop);"+
			"printf(\"user=%s home=%s game=%s\\n\",getenv(\"USER\"),getenv(\"HOME\"),getenv(\"LUANTI_GAME_PATH\"));"+
			"for(int i=0;i<argc;i++)printf(\"argv[%d]=%s\\n\",i,argv[i]);fflush(stdout);for(;;)pause();}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(cc, "-o", fixture.paths["binary_path"], source).CombinedOutput(); err != nil {
		t.Fatalf("compile fake server: %v\n%s", err, output)
	}
	// The service account must be able to traverse the fixture tree.
	for dir := fixture.root; dir != "/" && dir != "/tmp"; dir = filepath.Dir(dir) {
		_ = os.Chmod(dir, 0755)
	}
	for _, path := range fixture.paths {
		_ = os.Chmod(filepath.Dir(path), 0755)
		_ = os.Chmod(path, 0755)
	}
	_ = os.Chmod(fixture.paths["binary_path"], 0755)
	if err := os.MkdirAll(fixture.paths["user_path"], 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{fixture.paths["user_path"], filepath.Join(fixture.paths["worlds_path"], "main")} {
		if err := os.Chown(path, 1000, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fixture.manager.updatePaths(map[string]any{"run_as_user": "luanti", "selected_world": "main"}); err != nil {
		t.Fatal(err)
	}
	result, err := fixture.manager.start()
	if err != nil {
		t.Fatal(err)
	}
	if result["running"] != true {
		t.Fatalf("start result wrong: %v", result)
	}
	pid := result["pid"].(int)
	status, err := fixture.manager.status()
	if err != nil || status["running"] != true || status["pid"] != pid {
		t.Fatalf("status after start: %v %v", status, err)
	}
	procStatus, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(procStatus), "Uid:\t1000\t1000") {
		t.Fatalf("server did not drop to the selected account:\n%s", procStatus)
	}
	if !strings.Contains(string(procStatus), "Groups:\t1000 1002") &&
		!strings.Contains(string(procStatus), "Groups:\t1002 1000") {
		t.Fatalf("server supplementary groups wrong:\n%s", procStatus)
	}
	if _, err := fixture.manager.start(); err == nil {
		t.Fatal("second start accepted while running")
	}
	if _, err := fixture.manager.saveConfig("", json.Number("30000"), ""); err == nil {
		t.Fatal("config change accepted while running")
	}
	stopped, err := fixture.manager.stop()
	if err != nil || stopped["stopped"] != true {
		t.Fatalf("stop: %v %v", stopped, err)
	}
	if fixture.manager.isRunning() {
		t.Fatal("server still running after stop")
	}
	again, err := fixture.manager.stop()
	if err != nil || again["already_stopped"] != true {
		t.Fatalf("second stop: %v %v", again, err)
	}
	logText := fixture.manager.logTail()
	if !strings.Contains(logText, "user=luanti") ||
		!strings.Contains(logText, "home="+fixture.paths["user_path"]) ||
		!strings.Contains(logText, "--world") {
		t.Fatalf("server environment/argv wrong:\n%s", logText)
	}
	// Restart from stopped state starts again. A fresh manager (as after a
	// WebUI restart) must recognise and stop the external process record.
	if _, err := fixture.manager.restart(); err != nil {
		t.Fatal(err)
	}
	if !fixture.manager.isRunning() {
		t.Fatal("server not running after restart")
	}
	fresh := newLuantiManager(fixture.manager.stateRoot, fixture.manager.prefsPath, false)
	if !fresh.isRunning() {
		t.Fatal("fresh manager does not recognise the running server")
	}
	if _, err := fresh.stop(); err != nil {
		t.Fatal(err)
	}
	if fixture.manager.isRunning() {
		t.Fatal("server still running after external stop")
	}
}

func TestLuantiPrepareOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown requires root")
	}
	fixture := newLuantiFixture(t)
	if err := os.WriteFile(fixture.worldFile("data.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.prepareSelectedWorld(); err == nil {
		t.Fatal("prepare-owner without an account accepted")
	}
	if _, err := fixture.manager.updatePaths(map[string]any{"run_as_user": "luanti"}); err != nil {
		t.Fatal(err)
	}
	result, err := fixture.manager.prepareSelectedWorld()
	if err != nil {
		t.Fatal(err)
	}
	if result["owner"] != "luanti" || result["entries"].(int) < 3 {
		t.Fatalf("prepare-owner result wrong: %v", result)
	}
	fi, err := os.Stat(fixture.worldFile("data.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if uid, _ := luantiOwner(fi); uid != 1000 {
		t.Fatalf("world file owner = %d, want 1000", uid)
	}
}

func luantiTestApp(t *testing.T, demo bool) (*App, *luantiFixture) {
	t.Helper()
	fixture := newLuantiFixture(t)
	oldPrefs := luantiPreferencesPath
	luantiPreferencesPath = filepath.Join(fixture.root, "etc", "luanti.json")
	t.Cleanup(func() { luantiPreferencesPath = oldPrefs })
	cfg := Config{
		ListenAddr: "127.0.0.1:8888", DemoMode: demo,
		AllowedRoots: []string{fixture.root}, PackageRoots: []string{fixture.root},
		StateDir:               filepath.Join(fixture.root, "state"),
		MaxUploadBytes:         512 << 20,
		MaxPackageBytes:        256 << 20,
		OperationTimeoutSecond: 30,
	}
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Seed the app manager with the fixture layout (same state/prefs files).
	manager := app.luantiManager()
	values := map[string]any{}
	for key, value := range fixture.paths {
		values[key] = value
	}
	values["selected_world"] = "main"
	if !demo {
		if _, err := manager.updatePaths(values); err != nil {
			t.Fatal(err)
		}
	}
	fixture.manager = manager
	return app, fixture
}

func luantiRequest(t *testing.T, app *App, method, path string, body []byte, contentType string) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Host = "127.0.0.1:8888"
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	recorder := httptest.NewRecorder()
	app.Handler().ServeHTTP(recorder, req)
	result := map[string]any{}
	if strings.Contains(recorder.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			t.Fatalf("%s %s: invalid JSON %q: %v", method, path, recorder.Body.String(), err)
		}
	} else {
		result["__text"] = recorder.Body.String()
	}
	return recorder.Code, result
}

func luantiPostJSON(t *testing.T, app *App, path string, payload map[string]any) (int, map[string]any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return luantiRequest(t, app, "POST", path, body, "application/json")
}

func TestLuantiHandlers(t *testing.T) {
	app, fixture := luantiTestApp(t, false)
	fixture.setAuthFile(t, "alice:hash:interact\n")
	if err := os.WriteFile(filepath.Join(fixture.paths["games_path"], "default", "README.md"), []byte("# Default\n"), 0644); err != nil {
		t.Fatal(err)
	}
	modPath := filepath.Join(fixture.paths["mods_path"], "example")
	if err := os.MkdirAll(modPath, 0755); err != nil {
		t.Fatal(err)
	}

	code, snapshot := luantiRequest(t, app, "GET", "/api/luanti", nil, "")
	if code != 200 || snapshot["demo"] != false {
		t.Fatalf("snapshot: %d %v", code, snapshot)
	}
	for _, key := range []string{"status", "config", "paths", "run_as_users", "games", "worlds", "mods", "skins", "userdata", "note"} {
		if _, present := snapshot[key]; !present {
			t.Errorf("snapshot missing %q", key)
		}
	}
	if len(snapshot["worlds"].([]any)) != 1 || len(snapshot["games"].([]any)) != 1 {
		t.Fatalf("snapshot categories wrong: %v", snapshot)
	}

	code, logResult := luantiRequest(t, app, "GET", "/api/luanti/log", nil, "")
	if code != 200 || logResult["__text"] != "" {
		t.Fatalf("log: %d %v", code, logResult)
	}
	code, readme := luantiRequest(t, app, "GET", "/api/luanti/readme?kind=games&name=default", nil, "")
	if code != 200 || readme["filename"] != "README.md" {
		t.Fatalf("readme: %d %v", code, readme)
	}
	code, players := luantiRequest(t, app, "GET", "/api/luanti/players", nil, "")
	if code != 200 || players["backend"] != "files" || len(players["players"].([]any)) != 1 {
		t.Fatalf("players: %d %v", code, players)
	}

	// Paths-only save rejects account/world keys.
	code, _ = luantiPostJSON(t, app, "/api/luanti/paths", map[string]any{
		"paths": map[string]any{"run_as_user": "root"},
	})
	if code != 400 {
		t.Fatalf("paths with account key: %d", code)
	}
	code, pathsResult := luantiPostJSON(t, app, "/api/luanti/paths", map[string]any{
		"paths": map[string]any{"skins_path": fixture.paths["skins_path"]},
	})
	if code != 200 || pathsResult["ok"] != true {
		t.Fatalf("paths save: %d %v", code, pathsResult)
	}

	// Decimal port is rejected; whole port saves.
	code, _ = luantiRequest(t, app, "POST", "/api/luanti/config",
		[]byte(`{"content":"","port":30000.5,"bind_address":""}`), "application/json")
	if code != 400 {
		t.Fatalf("decimal port config: %d", code)
	}
	code, configResult := luantiPostJSON(t, app, "/api/luanti/config", map[string]any{
		"paths":        map[string]any{"run_as_user": "root", "selected_world": "main"},
		"content":      "server_name = Test\n",
		"port":         30000,
		"bind_address": "",
	})
	if code != 200 || configResult["ok"] != true {
		t.Fatalf("config save: %d %v", code, configResult)
	}

	// Action requires the exact phrase.
	code, _ = luantiPostJSON(t, app, "/api/luanti/action", map[string]any{"action": "stop", "confirm": "STOP"})
	if code != 400 {
		t.Fatalf("action without exact confirm: %d", code)
	}
	code, actionResult := luantiPostJSON(t, app, "/api/luanti/action", map[string]any{"action": "stop", "confirm": "STOP LUANTI"})
	if code != 200 || actionResult["result"].(map[string]any)["already_stopped"] != true {
		t.Fatalf("stop action: %d %v", code, actionResult)
	}

	// World create/select/game, mod toggle.
	code, worldResult := luantiPostJSON(t, app, "/api/luanti/world", map[string]any{
		"action": "create", "name": "second", "gameid": "default",
	})
	if code != 200 || worldResult["result"].(map[string]any)["created"] != true {
		t.Fatalf("world create: %d %v", code, worldResult)
	}
	code, _ = luantiPostJSON(t, app, "/api/luanti/world", map[string]any{"action": "select", "name": "main"})
	if code != 200 {
		t.Fatalf("world select: %d", code)
	}
	code, _ = luantiPostJSON(t, app, "/api/luanti/world", map[string]any{
		"action": "game", "world": "second", "gameid": "default",
	})
	if code != 200 {
		t.Fatalf("world game: %d", code)
	}
	// Setting a world's game also selects it; switch back to main.
	code, _ = luantiPostJSON(t, app, "/api/luanti/world", map[string]any{"action": "select", "name": "main"})
	if code != 200 {
		t.Fatalf("world reselect: %d", code)
	}
	code, modResult := luantiPostJSON(t, app, "/api/luanti/mod", map[string]any{"name": "example", "enabled": true})
	if code != 200 || modResult["result"].(map[string]any)["enabled"] != true {
		t.Fatalf("mod toggle: %d %v", code, modResult)
	}

	// Player add/delete with exact confirmations.
	code, _ = luantiPostJSON(t, app, "/api/luanti/player", map[string]any{
		"action": "add", "name": "bob", "confirm": "CREATE PLAYER bob",
	})
	if code != 400 {
		t.Fatalf("player add without exact confirm: %d", code)
	}
	code, _ = luantiPostJSON(t, app, "/api/luanti/player", map[string]any{
		"action": "add", "name": "bob", "confirm": "CREATE PLAYER bob WITHOUT PASSWORD",
	})
	if code != 200 {
		t.Fatalf("player add: %d", code)
	}
	code, _ = luantiPostJSON(t, app, "/api/luanti/player", map[string]any{
		"action": "delete", "name": "bob", "confirm": "DELETE PLAYER bob",
	})
	if code != 200 {
		t.Fatalf("player delete: %d", code)
	}

	// Permissions require the exact ownership phrase.
	code, _ = luantiPostJSON(t, app, "/api/luanti/permissions", map[string]any{"confirm": "PREPARE WORLD OWNER second"})
	if code != 400 {
		t.Fatalf("permissions with wrong world phrase: %d", code)
	}
	if os.Geteuid() == 0 {
		code, permResult := luantiPostJSON(t, app, "/api/luanti/permissions", map[string]any{"confirm": "PREPARE WORLD OWNER main"})
		if code != 200 || permResult["result"].(map[string]any)["owner"] != "root" {
			t.Fatalf("permissions: %d %v", code, permResult)
		}
	}

	// Item upload (zip), backup, backups list, download, delete.
	var zipBuffer bytes.Buffer
	zipWriter := zip.NewWriter(&zipBuffer)
	writer, err := zipWriter.Create("uploaded/mod.conf")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("name = Uploaded\n")); err != nil {
		t.Fatal(err)
	}
	if err := zipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	code, uploadResult := luantiRequest(t, app, "POST", "/api/luanti/item/upload?kind=mods&name=uploaded",
		zipBuffer.Bytes(), "application/octet-stream")
	if code != 201 || uploadResult["result"].(map[string]any)["installed"] != true {
		t.Fatalf("item upload: %d %v", code, uploadResult)
	}
	code, backupResult := luantiPostJSON(t, app, "/api/luanti/item/backup", map[string]any{"kind": "mods", "name": "uploaded"})
	if code != 200 {
		t.Fatalf("item backup: %d %v", code, backupResult)
	}
	backupName := backupResult["result"].(map[string]any)["name"].(string)
	code, backups := luantiRequest(t, app, "GET", "/api/luanti/backups", nil, "")
	if code != 200 || len(backups["backups"].([]any)) == 0 {
		t.Fatalf("backups list: %d %v", code, backups)
	}
	code, download := luantiRequest(t, app, "GET", "/api/luanti/backup?name="+backupName, nil, "")
	if code != 200 || len(download["__text"].(string)) == 0 {
		t.Fatalf("backup download: %d", code)
	}
	code, _ = luantiPostJSON(t, app, "/api/luanti/item/delete", map[string]any{
		"kind": "mods", "name": "uploaded", "confirm": "DELETE mods uploaded",
	})
	if code != 200 {
		t.Fatalf("item delete: %d", code)
	}
	if _, err := os.Lstat(filepath.Join(fixture.paths["mods_path"], "uploaded")); !os.IsNotExist(err) {
		t.Fatal("uploaded mod still exists after delete")
	}

	// Audit records the actions without submitted values.
	auditLog, err := os.ReadFile(filepath.Join(fixture.root, "state", "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"luanti-paths-save", "luanti-config-save", "luanti-player-add", "luanti-import", "luanti-delete"} {
		if !strings.Contains(string(auditLog), action) {
			t.Errorf("audit log missing %s", action)
		}
	}
	// Oversized JSON falls through to the generic 500 like Python's
	// unhandled OverflowError in the Luanti handlers.
	code, _ = luantiRequest(t, app, "POST", "/api/luanti/action",
		bytes.Repeat([]byte("x"), 20000), "application/json")
	if code != 500 {
		t.Fatalf("oversized JSON = %d, want 500", code)
	}
}

func TestLuantiDemoHandlers(t *testing.T) {
	app, _ := luantiTestApp(t, true)
	code, snapshot := luantiRequest(t, app, "GET", "/api/luanti", nil, "")
	if code != 200 || snapshot["demo"] != true {
		t.Fatalf("demo snapshot: %d %v", code, snapshot)
	}
	if len(snapshot["games"].([]any)) != 0 || len(snapshot["run_as_users"].([]any)) != 0 {
		t.Fatalf("demo snapshot must not list host data: %v", snapshot)
	}
	code, players := luantiRequest(t, app, "GET", "/api/luanti/players", nil, "")
	if code != 200 || players["demo"] != true || players["available"] != false {
		t.Fatalf("demo players: %d %v", code, players)
	}
	code, backups := luantiRequest(t, app, "GET", "/api/luanti/backups", nil, "")
	if code != 200 || backups["demo"] != true || len(backups["backups"].([]any)) != 0 {
		t.Fatalf("demo backups: %d %v", code, backups)
	}
	code, logResult := luantiRequest(t, app, "GET", "/api/luanti/log", nil, "")
	if code != 200 || !strings.Contains(logResult["__text"].(string), "Demo mode") {
		t.Fatalf("demo log: %d %v", code, logResult)
	}
	for _, path := range []string{
		"/api/luanti/paths", "/api/luanti/config", "/api/luanti/action",
		"/api/luanti/world", "/api/luanti/mod", "/api/luanti/player",
		"/api/luanti/permissions", "/api/luanti/item/backup", "/api/luanti/item/delete",
	} {
		code, _ := luantiPostJSON(t, app, path, map[string]any{})
		if code != http.StatusLocked {
			t.Errorf("demo POST %s = %d, want 423", path, code)
		}
	}
	code, _ = luantiRequest(t, app, "POST", "/api/luanti/item/upload?kind=mods&name=x",
		[]byte("zip"), "application/octet-stream")
	if code != http.StatusLocked {
		t.Errorf("demo upload = %d, want 423", code)
	}
}

func TestLuantiRoutesRegistered(t *testing.T) {
	app, _ := luantiTestApp(t, true)
	routes := app.luantiRoutes()
	if len(routes) != 16 {
		t.Fatalf("luanti routes = %d, want 16", len(routes))
	}
	contract := map[string]bool{}
	for _, entry := range apiContract {
		contract[entry.Method+" "+entry.Path] = true
	}
	for _, route := range routes {
		if !contract[route.Method+" "+route.Path] {
			t.Errorf("route %s %s not in API contract", route.Method, route.Path)
		}
	}
}

func TestLuantiSQLiteRebuildPreservesSchema(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available to build the SQLite fixture")
	}
	fixture := newLuantiFixture(t)
	if err := os.WriteFile(fixture.worldFile("world.mt"), []byte("gameid = default\nauth_backend = sqlite3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	create := "import sqlite3,sys\n" +
		"db=sqlite3.connect(sys.argv[1])\n" +
		"db.execute('PRAGMA page_size=512')\n" +
		"db.execute('PRAGMA encoding=\"UTF-16le\"')\n" +
		"db.execute('CREATE TABLE auth (id INTEGER PRIMARY KEY AUTOINCREMENT, name VARCHAR(32) UNIQUE, password VARCHAR(512), last_login INTEGER)')\n" +
		"db.execute('CREATE TABLE user_privileges (id INTEGER, privilege VARCHAR(32), PRIMARY KEY (id, privilege))')\n" +
		"db.execute('CREATE TABLE extra (id INTEGER PRIMARY KEY, payload TEXT UNIQUE)')\n" +
		"db.execute('CREATE INDEX auth_last_login_idx ON auth(last_login)')\n" +
		"db.execute('CREATE VIEW player_names AS SELECT name FROM auth')\n" +
		"db.execute(\"CREATE TRIGGER auth_touch AFTER INSERT ON auth BEGIN UPDATE extra SET payload=payload WHERE id=1; END\")\n" +
		"db.executemany('INSERT INTO auth(name,password,last_login) VALUES (?,?,?)', [('player%04d'%i,'h',i) for i in range(3000)])\n" +
		"db.executemany('INSERT INTO extra(payload) VALUES (?)', [('x'*1000+str(i),) for i in range(50)])\n" +
		"db.execute(\"INSERT INTO user_privileges VALUES (1,'interact')\")\n" +
		"db.execute('PRAGMA user_version=7')\n" +
		"db.commit(); db.close()\n"
	if output, err := exec.Command(python, "-c", create, fixture.worldFile("auth.sqlite")).CombinedOutput(); err != nil {
		t.Fatalf("create SQLite fixture: %v\n%s", err, output)
	}
	if names := luantiPlayerNames(t, fixture.manager); len(names) != 3000 {
		t.Fatalf("UTF-16 player count = %d, want 3000", len(names))
	}
	if _, err := fixture.manager.playerAdd("zzbob"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.playerDelete("player0000"); err != nil {
		t.Fatal(err)
	}
	verify := "import sqlite3,sys\n" +
		"db=sqlite3.connect(sys.argv[1])\n" +
		"print(db.execute('PRAGMA integrity_check').fetchone()[0])\n" +
		"print(db.execute('PRAGMA foreign_key_check').fetchall())\n" +
		"print(db.execute('SELECT count(*) FROM auth').fetchone()[0])\n" +
		"print(db.execute('SELECT count(*) FROM extra').fetchone()[0])\n" +
		"print(db.execute(\"SELECT count(*) FROM sqlite_master WHERE name IN ('auth_last_login_idx','player_names','auth_touch')\").fetchone()[0])\n" +
		"print(db.execute('PRAGMA user_version').fetchone()[0])\n" +
		"print(db.execute(\"SELECT name FROM player_names WHERE name='zzbob'\").fetchone()[0])\n" +
		"print(db.execute(\"SELECT count(*) FROM auth WHERE name='player0000'\").fetchone()[0])\n"
	output, err := exec.Command(python, "-c", verify, fixture.worldFile("auth.sqlite")).CombinedOutput()
	if err != nil {
		t.Fatalf("verify rebuilt SQLite: %v\n%s", err, output)
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	want := []string{"ok", "[]", "3000", "50", "3", "7", "zzbob", "0"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("rebuilt database verification mismatch:\ngot  %v\nwant %v", lines, want)
	}
}

func TestLuantiSQLiteWithoutRowIDRefused(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available to build the SQLite fixture")
	}
	fixture := newLuantiFixture(t)
	if err := os.WriteFile(fixture.worldFile("world.mt"), []byte("gameid = default\nauth_backend = sqlite3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	create := "import sqlite3,sys\n" +
		"db=sqlite3.connect(sys.argv[1])\n" +
		"db.execute('CREATE TABLE auth (id INTEGER, name TEXT, password TEXT, last_login INTEGER, PRIMARY KEY(id)) WITHOUT ROWID')\n" +
		"db.execute(\"INSERT INTO auth VALUES (1,'alice','h',1)\")\n" +
		"db.commit(); db.close()\n"
	if output, err := exec.Command(python, "-c", create, fixture.worldFile("auth.sqlite")).CombinedOutput(); err != nil {
		t.Fatalf("create WITHOUT ROWID fixture: %v\n%s", err, output)
	}
	before, err := os.ReadFile(fixture.worldFile("auth.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.playerAdd("bob"); err == nil {
		t.Fatal("WITHOUT ROWID auth write accepted")
	}
	after, err := os.ReadFile(fixture.worldFile("auth.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("refused WITHOUT ROWID write mutated the database")
	}
}
