package webui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// usersFixture installs account files and fake account commands that mutate
// the fixture passwd/group files, mirroring shadow-utils argv semantics.
func usersFixture(t *testing.T) (app *App, dir, homeBase, argvLog, secretLog string) {
	t.Helper()
	dir = t.TempDir()
	homeBase = filepath.Join(dir, "home")
	binDir := filepath.Join(dir, "sbin")
	for _, sub := range []string{homeBase, binDir, filepath.Join(homeBase, "alice")} {
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatal(err)
		}
	}
	passwd := filepath.Join(dir, "passwd")
	group := filepath.Join(dir, "group")
	argvLog = filepath.Join(dir, "argv.log")
	secretLog = filepath.Join(dir, "secret.log")
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(passwd, "root:x:0:0:root:"+homeBase+"/root:/bin/sh\n"+
		"sys:x:100:100::/:/bin/sh\n"+
		"alice:x:1001:1001:Alice:"+homeBase+"/alice:/bin/sh\n")
	write(group, "root:x:0:\nusers:x:100:\nalice:x:1001:\ndev:x:1002:alice\nops:x:1003:\n")
	write(filepath.Join(dir, "login.defs"),
		"UID_MIN 1000\nUID_MAX 60000\nGID_MIN 1000\nGID_MAX 60000\nENCRYPT_METHOD SHA512\n")
	fakeShell := sysWriteFake(t, filepath.Join(dir, "fakeshell"), "#!/bin/sh\n")
	write(filepath.Join(dir, "shells"), "/bin/sh\n"+fakeShell+"\n")

	common := `#!/usr/bin/env python3
import os, sys
PASSWD = ` + pyQuoteFixture(passwd) + `
GROUP = ` + pyQuoteFixture(group) + `
ARGV_LOG = ` + pyQuoteFixture(argvLog) + `
def log():
    with open(ARGV_LOG, "a") as f:
        f.write(os.path.basename(sys.argv[0]) + " " + " ".join(sys.argv[1:]) + "\n")
def read(path):
    with open(path) as f:
        return [line.rstrip("\n") for line in f if line.strip()]
def write(path, lines):
    with open(path, "w") as f:
        f.write("\n".join(lines) + "\n")
def parse(args, valued):
    opts, rest = {}, []
    i = 0
    while i < len(args):
        arg = args[i]
        if arg in valued:
            opts[arg] = args[i + 1]
            i += 2
        elif arg.startswith("-"):
            opts[arg] = True
            i += 1
        else:
            rest.append(arg)
            i += 1
    return opts, rest
`
	sysWriteFake(t, filepath.Join(binDir, "useradd"), common+`
log()
if sys.argv[1:] == ["-D"]:
    print("GROUP=100")
    print("HOME=`+homeBase+`")
    print("SHELL=/bin/sh")
    print("SKEL=/ffp/etc/skel")
    print("CREATE_MAIL_SPOOL=no")
    sys.exit(0)
opts, rest = parse(sys.argv[1:], {"-u", "-g", "-d", "-s", "-c", "-G"})
username = rest[-1]
groups = read(GROUP)
uid = int(opts.get("-u", "1005"))
if "-U" in opts:
    gid = uid
    groups.append("%s:x:%d:" % (username, gid))
else:
    gid = next(int(g.split(":")[2]) for g in groups if g.split(":")[0] == opts["-g"])
users = read(PASSWD)
users.append("%s:x:%d:%d:%s:%s:%s" % (username, uid, gid, opts.get("-c", ""), opts["-d"], opts["-s"]))
write(PASSWD, users)
if "-G" in opts:
    wanted = opts["-G"].split(",")
    updated = []
    for line in groups:
        fields = line.split(":")
        if fields[0] in wanted:
            members = [m for m in fields[3].split(",") if m]
            if username not in members:
                members.append(username)
            fields[3] = ",".join(members)
            line = ":".join(fields)
        updated.append(line)
    groups = updated
write(GROUP, groups)
if "-m" in opts:
    os.makedirs(opts["-d"], exist_ok=True)
    try:
        os.chown(opts["-d"], uid, gid)
    except PermissionError:
        pass
`)
	sysWriteFake(t, filepath.Join(binDir, "usermod"), common+`
log()
opts, rest = parse(sys.argv[1:], {"-c", "-g", "-G", "-d", "-s"})
username = rest[-1]
groups = read(GROUP)
users = []
for line in read(PASSWD):
    fields = line.split(":")
    if fields[0] == username:
        if "-c" in opts:
            fields[4] = opts["-c"]
        if "-g" in opts:
            fields[3] = next(g.split(":")[2] for g in groups if g.split(":")[0] == opts["-g"])
        if "-d" in opts:
            if "-m" in opts:
                os.rename(fields[5], opts["-d"])
            fields[5] = opts["-d"]
        if "-s" in opts:
            fields[6] = opts["-s"]
        line = ":".join(fields)
    users.append(line)
write(PASSWD, users)
if "-G" in opts:
    wanted = opts["-G"].split(",")
    updated = []
    for line in groups:
        fields = line.split(":")
        if fields[0] in wanted:
            members = [m for m in fields[3].split(",") if m]
            if username not in members:
                members.append(username)
            fields[3] = ",".join(members)
            line = ":".join(fields)
        updated.append(line)
    write(GROUP, updated)
`)
	sysWriteFake(t, filepath.Join(binDir, "userdel"), common+`
log()
username = sys.argv[-1]
write(PASSWD, [line for line in read(PASSWD) if line.split(":")[0] != username])
`)
	sysWriteFake(t, filepath.Join(binDir, "chpasswd"), common+`
log()
data = sys.stdin.buffer.read()
with open(`+pyQuoteFixture(secretLog)+`, "wb") as f:
    f.write(data)
`)

	sysSwap(t, &accountBinDir, binDir)
	sysSwap(t, &loginDefsPath, filepath.Join(dir, "login.defs"))
	sysSwap(t, &groupFilePath, group)
	sysSwap(t, &passwdFilePath, passwd)
	sysSwap(t, &shellsFilePath, filepath.Join(dir, "shells"))
	sysSwap(t, &ffpHomeBase, homeBase)
	return sysTestApp(t, false), dir, homeBase, argvLog, secretLog
}

func pyQuoteFixture(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func TestUsersGetSnapshot(t *testing.T) {
	app, _, _, _, _ := usersFixture(t)
	rec := sysRequest(t, app, "GET", "/api/users", "")
	if rec.Code != 200 {
		t.Fatalf("users = %d %s", rec.Code, rec.Body.String())
	}
	data := sysDecodeMap(t, rec)
	users := data["users"].([]any)
	if len(users) != 3 {
		t.Fatalf("users = %v", users)
	}
	byName := map[string]map[string]any{}
	for _, raw := range users {
		user := raw.(map[string]any)
		byName[user["username"].(string)] = user
	}
	if byName["alice"]["can_manage"] != true || byName["alice"]["primary_group"] != "alice" {
		t.Errorf("alice = %v", byName["alice"])
	}
	if byName["root"]["can_manage"] != false || byName["root"]["can_password"] != true {
		t.Errorf("root = %v", byName["root"])
	}
	if byName["sys"]["can_manage"] != false || byName["sys"]["can_password"] != false {
		t.Errorf("sys = %v", byName["sys"])
	}
	groups := data["groups"].([]any)
	if len(groups) != 3 {
		t.Errorf("eligible groups = %v, want alice/dev/ops only", groups)
	}
	policy := data["policy"].(map[string]any)
	if policy["password_algorithm"] != "SHA512" || policy["uid_min"] != float64(1000) {
		t.Errorf("policy = %v", policy)
	}
}

func TestUsersUnavailableSnapshot(t *testing.T) {
	sysSwap(t, &accountBinDir, t.TempDir())
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "GET", "/api/users", "")
	if rec.Code != 503 {
		t.Errorf("users without useradd = %d, want 503", rec.Code)
	}
}

func TestUserAddEditPasswordActionDelete(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for home directory ownership verification")
	}
	app, _, homeBase, argvLog, secretLog := usersFixture(t)
	bobHome := filepath.Join(homeBase, "bob")
	rec := sysRequest(t, app, "POST", "/api/users/add",
		`{"username":"bob","confirm":"CREATE bob","comment":"Bob","private_group":true,`+
			`"create_home":true,"extra_gids":["1002"],"home":"`+bobHome+`","shell":"/bin/sh"}`)
	if rec.Code != 201 {
		t.Fatalf("add bob = %d %s", rec.Code, rec.Body.String())
	}
	if fi, err := os.Stat(bobHome); err != nil || !fi.IsDir() {
		t.Errorf("bob home not created: %v", err)
	}
	// Duplicate and validation failures.
	rec = sysRequest(t, app, "POST", "/api/users/add",
		`{"username":"bob","confirm":"CREATE bob","private_group":true,"home":"`+
			filepath.Join(homeBase, "bob2")+`","shell":"/bin/sh"}`)
	if rec.Code != 409 {
		t.Errorf("add duplicate = %d, want 409", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/users/add",
		`{"username":"Bad Name","confirm":"CREATE Bad Name"}`)
	if rec.Code != 400 {
		t.Errorf("add bad login = %d, want 400", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/users/add",
		`{"username":"carol","confirm":"CREATE carol","primary_gid":"1003","home":"/etc/carol","shell":"/bin/sh"}`)
	if rec.Code != 400 {
		t.Errorf("add home outside base = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "POST", "/api/users/add",
		`{"username":"carol","confirm":"CREATE carol","primary_gid":"100","home":"`+
			filepath.Join(homeBase, "carol")+`","shell":"/bin/sh"}`)
	if rec.Code != 400 {
		t.Errorf("add primary group outside range = %d, want 400", rec.Code)
	}

	// Edit alice: comment, supplementary group append, primary group change.
	rec = sysRequest(t, app, "POST", "/api/users/edit",
		`{"username":"alice","confirm":"UPDATE alice","comment":"Alice A",`+
			`"primary_gid":"1003","add_gids":["1003"],"home":"`+filepath.Join(homeBase, "alice")+
			`","shell":"/bin/sh"}`)
	if rec.Code != 200 {
		t.Fatalf("edit alice = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "POST", "/api/users/edit",
		`{"username":"root","confirm":"UPDATE root","comment":"x"}`)
	if rec.Code != 400 {
		t.Errorf("edit root = %d, want 400", rec.Code)
	}

	// Password goes via stdin only, never argv.
	rec = sysRequest(t, app, "POST", "/api/users/password",
		`{"username":"alice","confirm":"SET PASSWORD alice","password":"fixture-pass-1","password_confirm":"fixture-pass-1"}`)
	if rec.Code != 200 {
		t.Fatalf("password = %d %s", rec.Code, rec.Body.String())
	}
	secret, _ := os.ReadFile(secretLog)
	if string(secret) != "alice:fixture-pass-1\n" {
		t.Errorf("chpasswd stdin = %q", secret)
	}
	argv, _ := os.ReadFile(argvLog)
	if strings.Contains(string(argv), "fixture-pass-1") {
		t.Errorf("password leaked into argv log")
	}
	rec = sysRequest(t, app, "POST", "/api/users/password",
		`{"username":"alice","confirm":"SET PASSWORD alice","password":"a:b","password_confirm":"a:b"}`)
	if rec.Code != 400 {
		t.Errorf("password with colon = %d, want 400", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/users/password",
		`{"username":"root","confirm":"SET PASSWORD root","password":"root-fixture-1","password_confirm":"root-fixture-1"}`)
	if rec.Code != 200 {
		t.Errorf("root password = %d %s", rec.Code, rec.Body.String())
	}

	rec = sysRequest(t, app, "POST", "/api/users/action",
		`{"username":"bob","action":"lock","confirm":"LOCK bob"}`)
	if rec.Code != 200 {
		t.Fatalf("lock = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "POST", "/api/users/delete",
		`{"username":"sys","confirm":"DELETE sys"}`)
	if rec.Code != 400 {
		t.Errorf("delete system user = %d, want 400", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/users/delete",
		`{"username":"bob","confirm":"DELETE bob"}`)
	if rec.Code != 200 {
		t.Fatalf("delete bob = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(bobHome); err != nil {
		t.Errorf("bob home must be retained after delete: %v", err)
	}
	argv, _ = os.ReadFile(argvLog)
	for _, want := range []string{"useradd -U", "-G dev", "-a -G ops", "usermod -L bob", "userdel bob"} {
		if !strings.Contains(string(argv), want) {
			t.Errorf("argv log missing %q:\n%s", want, argv)
		}
	}
	if strings.Contains(string(argv), "userdel -r") {
		t.Errorf("userdel must not use -r")
	}
}
