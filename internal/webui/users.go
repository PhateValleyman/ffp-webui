package webui

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Fixed account target paths, as variables for tests. Account commands are
// resolved only below accountBinDir, mirroring Python account_command.
var (
	accountBinDir  = "/ffp/sbin"
	loginDefsPath  = "/etc/login.defs"
	groupFilePath  = "/etc/group"
	passwdFilePath = "/etc/passwd"
	shellsFilePath = "/etc/shells"
	ffpHomeBase    = "/ffp/home"
	defaultShells  = []string{"/ffp/bin/bash", "/bin/sh"}
)

var (
	loginPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	groupPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,31}$`)
)

type accountGroup struct {
	Name    string   `json:"name"`
	GID     int64    `json:"gid"`
	Members []string `json:"members"`
}

type accountUser struct {
	Username            string   `json:"username"`
	UID                 int64    `json:"uid"`
	GID                 int64    `json:"gid"`
	PrimaryGroup        string   `json:"primary_group"`
	SupplementaryGroups []string `json:"supplementary_groups"`
	Gecos               string   `json:"gecos"`
	Home                string   `json:"home"`
	Shell               string   `json:"shell"`
	CanManage           bool     `json:"can_manage"`
	CanPassword         bool     `json:"can_password"`
}

type accountSnapshot struct {
	Users     []accountUser
	Groups    []accountGroup // eligible groups only
	AllGroups []accountGroup
	Shells    []string
	HomeBases []string
	Policy    map[string]any
}

func effectivePasswordAlgorithm(loginDefs map[string]string) string {
	if configured := loginDefs["encrypt_method"]; configured != "" {
		return strings.ToUpper(configured)
	}
	if strings.EqualFold(loginDefs["md5_crypt_enab"], "YES") {
		return "MD5"
	}
	return "DES"
}

// accountSnapshotData mirrors Python account_snapshot. Shadow and
// group-password fields are never read.
func accountSnapshotData() (*accountSnapshot, error) {
	useradd := filepath.Join(accountBinDir, "useradd")
	if !regularExecutable(useradd) {
		return nil, fmt.Errorf("Target /ffp/sbin/useradd is unavailable")
	}
	defaults := map[string]string{}
	output, err := runFixed([]string{useradd, "-D"}, 5*time.Second)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(output, "\n") {
		if key, value, found := strings.Cut(strings.TrimSpace(line), "="); found {
			defaults[key] = value
		}
	}
	limits := map[string]int64{}
	limitText := map[string]string{}
	data, err := os.ReadFile(loginDefsPath)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(strings.SplitN(line, "#", 2)[0])
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "UID_MIN", "UID_MAX", "GID_MIN", "GID_MAX":
			if value, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				limits[strings.ToLower(fields[0])] = value
			}
		case "ENCRYPT_METHOD", "MD5_CRYPT_ENAB":
			limitText[strings.ToLower(fields[0])] = strings.ToUpper(fields[1])
		}
	}
	for _, key := range []string{"uid_min", "uid_max", "gid_min", "gid_max"} {
		if _, present := limits[key]; !present {
			return nil, fmt.Errorf("Required account range is missing from /etc/login.defs")
		}
	}
	if limits["uid_min"] <= 0 || limits["uid_max"] < limits["uid_min"] || limits["gid_max"] < limits["gid_min"] {
		return nil, fmt.Errorf("Invalid UID/GID range in /etc/login.defs")
	}
	groups := []accountGroup{}
	groupData, err := os.ReadFile(groupFilePath)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(groupData), "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), ":")
		if len(fields) < 4 || !groupPattern.MatchString(fields[0]) {
			continue
		}
		gid, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			continue
		}
		members := []string{}
		for _, member := range strings.Split(fields[3], ",") {
			if member != "" {
				members = append(members, member)
			}
		}
		groups = append(groups, accountGroup{Name: fields[0], GID: gid, Members: members})
	}
	groupByGID := map[int64]string{}
	for _, group := range groups {
		if _, present := groupByGID[group.GID]; !present {
			groupByGID[group.GID] = group.Name
		}
	}
	users := []accountUser{}
	passwdData, err := os.ReadFile(passwdFilePath)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(passwdData), "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), ":")
		if len(fields) != 7 {
			continue
		}
		uid, uidErr := strconv.ParseInt(fields[2], 10, 64)
		gid, gidErr := strconv.ParseInt(fields[3], 10, 64)
		if uidErr != nil || gidErr != nil {
			continue
		}
		supplementary := []string{}
		for _, group := range groups {
			for _, member := range group.Members {
				if member == fields[0] {
					supplementary = append(supplementary, group.Name)
					break
				}
			}
		}
		users = append(users, accountUser{
			Username: fields[0], UID: uid, GID: gid,
			PrimaryGroup: groupByGID[gid], SupplementaryGroups: supplementary,
			Gecos: fields[4], Home: fields[5], Shell: fields[6],
			CanManage: uid >= limits["uid_min"] && uid <= limits["uid_max"] && uid != 0 && fields[0] != "root",
			CanPassword: (uid == 0 && fields[0] == "root") ||
				(uid >= limits["uid_min"] && uid <= limits["uid_max"]),
		})
		if len(users) >= 4096 {
			break
		}
	}
	shellSet := map[string]bool{}
	for _, shell := range defaultShells {
		shellSet[shell] = true
	}
	if shellsData, err := os.ReadFile(shellsFilePath); err == nil {
		for _, line := range strings.Split(string(shellsData), "\n") {
			shell := strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
			if strings.HasPrefix(shell, "/") {
				shellSet[shell] = true
			}
		}
	}
	shells := []string{}
	for shell := range shellSet {
		if regularExecutable(shell) {
			shells = append(shells, shell)
		}
	}
	sort.Strings(shells)
	homeBases := []string{}
	for _, base := range []string{defaults["HOME"], ffpHomeBase} {
		if base == "" || !strings.HasPrefix(base, "/") || filepath.Clean(base) != base {
			continue
		}
		if fi, err := os.Stat(base); err != nil || !fi.IsDir() {
			continue
		}
		duplicate := false
		for _, existing := range homeBases {
			if existing == base {
				duplicate = true
			}
		}
		if !duplicate {
			homeBases = append(homeBases, base)
		}
	}
	eligible := []accountGroup{}
	for _, group := range groups {
		if group.GID >= limits["gid_min"] && group.GID <= limits["gid_max"] {
			eligible = append(eligible, group)
		}
	}
	algorithm := effectivePasswordAlgorithm(limitText)
	passwordMethod := algorithm
	if algorithm == "DES" {
		if _, present := limitText["encrypt_method"]; !present {
			passwordMethod = "DES (local chpasswd manual default; ENCRYPT_METHOD unset)"
		}
	}
	policy := map[string]any{}
	for key, value := range limits {
		policy[key] = value
	}
	for key, value := range limitText {
		policy[key] = value
	}
	defaultGroupExists := false
	for _, group := range groups {
		if strconv.FormatInt(group.GID, 10) == defaults["GROUP"] {
			defaultGroupExists = true
		}
	}
	policy["default_group"] = defaults["GROUP"]
	policy["default_group_exists"] = defaultGroupExists
	policy["home_base"] = defaults["HOME"]
	policy["default_shell"] = defaults["SHELL"]
	policy["skeleton"] = defaults["SKEL"]
	policy["create_mail_spool"] = defaults["CREATE_MAIL_SPOOL"]
	policy["password_algorithm"] = algorithm
	policy["password_method"] = passwordMethod
	return &accountSnapshot{
		Users: users, Groups: eligible, AllGroups: groups,
		Shells: shells, HomeBases: homeBases, Policy: policy,
	}, nil
}

func accountLogin(raw any) (string, error) {
	value, ok := raw.(string)
	if !ok || !loginPattern.MatchString(value) {
		return "", fmt.Errorf("Login must use lowercase letters, digits, underscore, and hyphen; it must start with a letter or underscore and be at most 32 characters")
	}
	return value, nil
}

func accountComment(raw any) (string, error) {
	value, ok := raw.(string)
	if !ok || utf8.RuneCountInString(value) > 200 || strings.ContainsAny(value, "\x00\r\n:") {
		return "", fmt.Errorf("Comment must be at most 200 characters and cannot contain colon or line breaks")
	}
	if strings.HasPrefix(value, "-") {
		return "", fmt.Errorf("Comment cannot begin with a dash")
	}
	return value, nil
}

func accountHome(raw any, snapshot *accountSnapshot) (string, error) {
	value, ok := raw.(string)
	if !ok || !strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\x00\r\n:") ||
		filepath.Clean(value) != value {
		return "", fmt.Errorf("Home must be a normalized absolute path")
	}
	base := ""
	for _, candidate := range snapshot.HomeBases {
		if strings.HasPrefix(value, strings.TrimSuffix(candidate, "/")+"/") {
			base = candidate
			break
		}
	}
	if base == "" {
		return "", fmt.Errorf("Home must be below an existing NAS home base (/home or /ffp/home)")
	}
	parent := filepath.Dir(value)
	if fi, err := os.Stat(parent); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("The parent directory of home must already exist")
	}
	relParent, err := filepath.Rel(base, parent)
	if err != nil {
		return "", fmt.Errorf("Invalid home parent path")
	}
	if relParent != "." {
		current := base
		for _, part := range strings.Split(relParent, "/") {
			if part == "" || part == "." || part == ".." {
				return "", fmt.Errorf("Invalid home parent path")
			}
			current = filepath.Join(current, part)
			fi, err := os.Lstat(current)
			if err != nil {
				return "", fmt.Errorf("Home parent path is not available")
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return "", fmt.Errorf("Home parent path contains a symlink or non-directory")
			}
		}
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", fmt.Errorf("Home parent resolves outside its NAS home base")
	}
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("Home parent resolves outside its NAS home base")
	}
	if realParent != realBase && !strings.HasPrefix(realParent, strings.TrimSuffix(realBase, "/")+"/") {
		return "", fmt.Errorf("Home parent resolves outside its NAS home base")
	}
	return value, nil
}

func accountShell(raw any, snapshot *accountSnapshot) (string, error) {
	value, ok := raw.(string)
	if ok {
		for _, shell := range snapshot.Shells {
			if value == shell {
				return value, nil
			}
		}
	}
	return "", fmt.Errorf("Choose an existing executable shell from the NAS list")
}

func accountGroupIDs(raw any, snapshot *accountSnapshot) ([]int64, error) {
	values, ok := raw.([]any)
	if !ok || len(values) > 64 {
		return nil, fmt.Errorf("Group list must contain up to 64 existing user groups")
	}
	allowed := map[int64]bool{}
	for _, group := range snapshot.Groups {
		allowed[group.GID] = true
	}
	result := []int64{}
	for _, value := range values {
		gid, valid := pyInt(value)
		if !valid {
			return nil, fmt.Errorf("Invalid group ID")
		}
		if !allowed[gid] {
			return nil, fmt.Errorf("A selected group no longer exists or is outside the configured GID range")
		}
		duplicate := false
		for _, existing := range result {
			if existing == gid {
				duplicate = true
			}
		}
		if !duplicate {
			result = append(result, gid)
		}
	}
	return result, nil
}

func findAccountUser(snapshot *accountSnapshot, username string, allowRootPassword bool) (*accountUser, error) {
	for i := range snapshot.Users {
		user := &snapshot.Users[i]
		if user.Username != username {
			continue
		}
		if user.UID == 0 && user.Username == "root" && allowRootPassword {
			return user, nil
		}
		if !user.CanManage {
			return nil, fmt.Errorf("System and root accounts are read-only for this operation")
		}
		return user, nil
	}
	return nil, fmt.Errorf("Account was not found")
}

func accountCommand(name string, args []string, timeout time.Duration) (string, error) {
	path := filepath.Join(accountBinDir, name)
	if !regularExecutable(path) {
		return "", fmt.Errorf("Target account command is unavailable: %s", name)
	}
	return runFixed(append([]string{path}, args...), timeout)
}

func groupNamesByGID(groups []accountGroup) map[int64]string {
	names := map[int64]string{}
	for _, group := range groups {
		names[group.GID] = group.Name
	}
	return names
}

func (a *App) handleUsersGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"users": []any{}, "groups": []any{}, "shells": []string{"/ffp/bin/bash"},
			"home_bases": []string{"/home", "/ffp/home"},
			"policy": map[string]any{
				"uid_min": 501, "uid_max": 60000, "gid_min": 500, "gid_max": 60000,
				"default_group": "100", "default_group_exists": false,
				"home_base": "/home", "default_shell": "",
				"skeleton": "/ffp/etc/skel", "create_mail_spool": "no",
				"password_algorithm": "unknown", "password_method": "NAS default (demo)",
			},
			"demo": true,
			"note": "Demo mode; account files are not read and mutations are blocked.",
		})
		return
	}
	snapshot, err := accountSnapshotData()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable,
			"The local account inventory or configured useradd defaults could not be read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"users": snapshot.Users, "groups": snapshot.Groups,
		"shells": snapshot.Shells, "home_bases": snapshot.HomeBases,
		"policy": snapshot.Policy, "demo": false,
		"note": "Read-only /etc/passwd, /etc/group, and account defaults; shadow and group-password fields are never read. Root and UID values outside the normal-user range are protected.",
	})
}

func (a *App) handleUserAdd(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 16384)
	if !ok {
		return
	}
	username, err := accountLogin(req["username"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !confirmEquals(req, "CREATE "+username) {
		writeError(w, http.StatusBadRequest, "Exact account-creation confirmation required")
		return
	}
	snapshot, err := accountSnapshotData()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Account defaults and local groups could not be read")
		return
	}
	for _, user := range snapshot.Users {
		if user.Username == username {
			writeError(w, http.StatusConflict, "That login already exists")
			return
		}
	}
	commentRaw, present := req["comment"]
	if !present {
		commentRaw = ""
	}
	comment, err := accountComment(commentRaw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	privateGroup := false
	if raw, present := req["private_group"]; present {
		value, isBool := raw.(bool)
		if !isBool {
			writeError(w, http.StatusBadRequest, "private_group must be true or false")
			return
		}
		privateGroup = value
	}
	args := []string{}
	var primaryGID int64
	if privateGroup {
		for _, group := range snapshot.AllGroups {
			if group.Name == username {
				writeError(w, http.StatusConflict,
					"A same-name group already exists; choose it as the primary group instead")
				return
			}
		}
		args = append(args, "-U")
	} else {
		value, valid := pyInt(req["primary_gid"])
		if !valid {
			writeError(w, http.StatusBadRequest,
				"Choose an existing primary group or create a same-name private group")
			return
		}
		primaryGID = value
		name, exists := groupNamesByGID(snapshot.Groups)[primaryGID]
		if !exists {
			writeError(w, http.StatusBadRequest,
				"Primary group is not an existing user group in the configured GID range")
			return
		}
		args = append(args, "-N", "-g", name)
	}
	var requestedUID *int64
	if uidRaw, present := req["uid"]; present && uidRaw != nil && uidRaw != "" {
		value, valid := pyInt(uidRaw)
		if !valid {
			writeError(w, http.StatusBadRequest, "UID must be a number or blank for automatic allocation")
			return
		}
		if value < snapshot.Policy["uid_min"].(int64) || value > snapshot.Policy["uid_max"].(int64) {
			writeError(w, http.StatusBadRequest, "UID is outside the configured normal-user range")
			return
		}
		for _, user := range snapshot.Users {
			if user.UID == value {
				writeError(w, http.StatusConflict, "That UID is already assigned")
				return
			}
		}
		requestedUID = &value
		args = append(args, "-u", strconv.FormatInt(value, 10))
	}
	home, err := accountHome(req["home"], snapshot)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	homeInUse := false
	for _, user := range snapshot.Users {
		if user.Home == home {
			homeInUse = true
		}
	}
	if _, err := os.Lstat(home); err == nil {
		homeInUse = true
	}
	if homeInUse {
		writeError(w, http.StatusConflict, "Home path is already in use; choose a new, unused directory")
		return
	}
	shell, err := accountShell(req["shell"], snapshot)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	createHome := false
	if raw, present := req["create_home"]; present {
		value, isBool := raw.(bool)
		if !isBool {
			writeError(w, http.StatusBadRequest, "create_home must be true or false")
			return
		}
		createHome = value
	}
	extrasRaw, present := req["extra_gids"]
	if !present {
		extrasRaw = []any{}
	}
	extras, err := accountGroupIDs(extrasRaw, snapshot)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !privateGroup {
		filtered := []int64{}
		for _, gid := range extras {
			if gid != primaryGID {
				filtered = append(filtered, gid)
			}
		}
		extras = filtered
	}
	createFlag := "-M"
	if createHome {
		createFlag = "-m"
	}
	args = append(args, "-d", home, "-s", shell, createFlag)
	if comment != "" {
		args = append(args, "-c", comment)
	}
	if len(extras) > 0 {
		names := groupNamesByGID(snapshot.Groups)
		joined := []string{}
		for _, gid := range extras {
			joined = append(joined, names[gid])
		}
		args = append(args, "-G", strings.Join(joined, ","))
	}
	args = append(args, username)
	if _, err := accountCommand("useradd", args, 120*time.Second); err != nil {
		a.audit(r, "user_add", username, "failed")
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	verified, err := accountSnapshotData()
	if err != nil {
		a.audit(r, "user_add", username, "completed_unverified")
		writeError(w, http.StatusInternalServerError,
			"useradd returned success, but the account could not be verified; inspect the account list before retrying")
		return
	}
	var created *accountUser
	for i := range verified.Users {
		if verified.Users[i].Username == username {
			created = &verified.Users[i]
		}
	}
	createdOK := created != nil && created.Home == home && created.Shell == shell && created.Gecos == comment
	if created != nil {
		if requestedUID != nil {
			createdOK = createdOK && created.UID == *requestedUID
		} else {
			createdOK = createdOK && verified.Policy["uid_min"].(int64) <= created.UID &&
				created.UID <= verified.Policy["uid_max"].(int64)
		}
		if !privateGroup {
			createdOK = createdOK && created.GID == primaryGID
		} else {
			sameName := false
			for _, group := range verified.AllGroups {
				if group.Name == username && group.GID == created.GID {
					sameName = true
				}
			}
			createdOK = createdOK && sameName &&
				verified.Policy["gid_min"].(int64) <= created.GID &&
				created.GID <= verified.Policy["gid_max"].(int64)
		}
		for _, gid := range extras {
			member := false
			for _, group := range verified.AllGroups {
				if group.GID != gid {
					continue
				}
				for _, name := range group.Members {
					if name == username {
						member = true
					}
				}
			}
			createdOK = createdOK && member
		}
		if createHome {
			fi, err := os.Stat(home)
			createdOK = createdOK && err == nil && fi.IsDir() &&
				int64(fi.Sys().(*syscall.Stat_t).Uid) == created.UID
		}
	}
	if !createdOK {
		a.audit(r, "user_add", username, "completed_unverified")
		writeError(w, http.StatusInternalServerError,
			"useradd returned success, but the resulting account did not match the requested fields; inspect the account list before retrying")
		return
	}
	a.audit(r, "user_add", username, "ok")
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "username": username,
		"message": "Account created. Set its password separately; no password was sent to useradd.",
	})
}

func (a *App) handleUserEdit(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 16384)
	if !ok {
		return
	}
	username, err := accountLogin(req["username"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !confirmEquals(req, "UPDATE "+username) {
		writeError(w, http.StatusBadRequest, "Exact account-update confirmation required")
		return
	}
	snapshot, err := accountSnapshotData()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Account defaults and local groups could not be read")
		return
	}
	user, err := findAccountUser(snapshot, username, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	args := []string{}
	commentRaw, present := req["comment"]
	if !present {
		commentRaw = user.Gecos
	}
	comment, err := accountComment(commentRaw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if comment != user.Gecos {
		args = append(args, "-c", comment)
	}
	expectedGID := user.GID
	if raw, present := req["primary_gid"]; present {
		gid, valid := pyInt(raw)
		if !valid {
			writeError(w, http.StatusBadRequest, "Invalid primary group ID")
			return
		}
		expectedGID = gid
		if gid != user.GID {
			name, exists := groupNamesByGID(snapshot.Groups)[gid]
			if !exists {
				writeError(w, http.StatusBadRequest,
					"Primary group is not an existing user group in the configured GID range")
				return
			}
			args = append(args, "-g", name)
		}
	}
	addRaw, present := req["add_gids"]
	if !present {
		addRaw = []any{}
	}
	addGIDs, err := accountGroupIDs(addRaw, snapshot)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	currentGroupIDs := map[int64]bool{}
	for _, group := range snapshot.AllGroups {
		for _, member := range group.Members {
			if member == username {
				currentGroupIDs[group.GID] = true
			}
		}
	}
	filtered := []int64{}
	for _, gid := range addGIDs {
		if !currentGroupIDs[gid] && gid != user.GID {
			filtered = append(filtered, gid)
		}
	}
	addGIDs = filtered
	if len(addGIDs) > 0 {
		// -a is explicit: preserve every existing supplementary group.
		names := groupNamesByGID(snapshot.Groups)
		joined := []string{}
		for _, gid := range addGIDs {
			joined = append(joined, names[gid])
		}
		args = append(args, "-a", "-G", strings.Join(joined, ","))
	}
	moveHome := false
	if raw, present := req["move_home"]; present {
		value, isBool := raw.(bool)
		if !isBool {
			writeError(w, http.StatusBadRequest, "move_home must be true or false")
			return
		}
		moveHome = value
	}
	requestedHomeRaw, present := req["home"]
	if !present {
		requestedHomeRaw = user.Home
	}
	requestedHome, _ := requestedHomeRaw.(string)
	expectedHome := requestedHome
	if requestedHomeRaw != user.Home {
		home, err := accountHome(requestedHomeRaw, snapshot)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		expectedHome = home
		for _, other := range snapshot.Users {
			if other.Username != username && other.Home == home {
				writeError(w, http.StatusConflict, "Home path is already assigned to another account")
				return
			}
		}
		if moveHome {
			sourceHome, err := accountHome(user.Home, snapshot)
			if err != nil {
				writeError(w, http.StatusBadRequest,
					"Current home directory is unavailable or outside the managed home roots")
				return
			}
			sourceStat, err := os.Lstat(sourceHome)
			if err != nil {
				writeError(w, http.StatusBadRequest,
					"Current home directory is unavailable or outside the managed home roots")
				return
			}
			if sourceStat.Mode()&os.ModeSymlink != 0 || !sourceStat.IsDir() ||
				int64(sourceStat.Sys().(*syscall.Stat_t).Uid) != user.UID {
				writeError(w, http.StatusBadRequest,
					"Current home must be a non-symlink directory owned by this account before it can be moved")
				return
			}
			if _, err := os.Lstat(home); err == nil {
				writeError(w, http.StatusConflict,
					"Destination already exists; refusing to merge or overwrite it")
				return
			}
			args = append(args, "-m", "-d", home)
		} else {
			if destinationStat, err := os.Lstat(home); err == nil {
				if destinationStat.Mode()&os.ModeSymlink != 0 || !destinationStat.IsDir() ||
					int64(destinationStat.Sys().(*syscall.Stat_t).Uid) != user.UID {
					writeError(w, http.StatusConflict,
						"Existing home destination is not an owned, non-symlink directory")
					return
				}
			}
			args = append(args, "-d", home)
		}
	} else if moveHome {
		writeError(w, http.StatusBadRequest, "Move-home requires a changed destination path")
		return
	}
	requestedShellRaw, present := req["shell"]
	if !present {
		requestedShellRaw = user.Shell
	}
	shell := user.Shell
	if requestedShellRaw != user.Shell {
		value, err := accountShell(requestedShellRaw, snapshot)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		shell = value
	}
	if shell != user.Shell {
		args = append(args, "-s", shell)
	}
	if len(args) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "message": "No account fields changed.",
		})
		return
	}
	args = append(args, username)
	timeout := 60 * time.Second
	if moveHome {
		timeout = 300 * time.Second
	}
	if _, err := accountCommand("usermod", args, timeout); err != nil {
		a.audit(r, "user_edit", username, "failed")
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	verified, err := accountSnapshotData()
	if err != nil {
		a.audit(r, "user_edit", username, "completed_unverified")
		writeError(w, http.StatusInternalServerError,
			"usermod returned success, but the account could not be verified; inspect the account list before retrying")
		return
	}
	var updated *accountUser
	for i := range verified.Users {
		if verified.Users[i].Username == username {
			updated = &verified.Users[i]
		}
	}
	memberships := map[int64]bool{}
	for _, group := range verified.AllGroups {
		for _, member := range group.Members {
			if member == username {
				memberships[group.GID] = true
			}
		}
	}
	verifiedOK := updated != nil && updated.Gecos == comment && updated.GID == expectedGID &&
		updated.Home == expectedHome && updated.Shell == shell
	for _, gid := range addGIDs {
		verifiedOK = verifiedOK && memberships[gid]
	}
	if !verifiedOK {
		a.audit(r, "user_edit", username, "completed_unverified")
		writeError(w, http.StatusInternalServerError,
			"usermod returned success, but the resulting account did not match the requested fields; inspect the account list before retrying")
		return
	}
	a.audit(r, "user_edit", username, "ok")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "username": username,
		"message": "Account fields updated. Supplementary groups were appended, not replaced.",
	})
}

func (a *App) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	username, err := accountLogin(req["username"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !confirmEquals(req, "DELETE "+username) {
		writeError(w, http.StatusBadRequest, "Exact account-deletion confirmation required")
		return
	}
	snapshot, err := accountSnapshotData()
	if err != nil {
		a.audit(r, "user_delete", username, "failed")
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := findAccountUser(snapshot, username, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Deliberately no -r and no -f: retain home and avoid force removal.
	if _, err := accountCommand("userdel", []string{username}, 60*time.Second); err != nil {
		a.audit(r, "user_delete", username, "failed")
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	after, err := accountSnapshotData()
	if err != nil {
		a.audit(r, "user_delete", username, "failed")
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, user := range after.Users {
		if user.Username == username {
			a.audit(r, "user_delete", username, "completed_unverified")
			writeError(w, http.StatusInternalServerError,
				"userdel returned success, but the account still appears in /etc/passwd; inspect before retrying")
			return
		}
	}
	a.audit(r, "user_delete", username, "ok_home_retained")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "username": username,
		"message": "Account deleted without -r; home removal was not requested.",
	})
}

func (a *App) handleUserAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	username, err := accountLogin(req["username"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action, _, _ := reqStringField(req, "action")
	if action != "lock" && action != "unlock" {
		writeError(w, http.StatusBadRequest, "Allowed actions are lock and unlock")
		return
	}
	if !confirmEquals(req, strings.ToUpper(action)+" "+username) {
		writeError(w, http.StatusBadRequest, "Exact account-action confirmation required")
		return
	}
	snapshot, err := accountSnapshotData()
	if err != nil {
		a.audit(r, "user_"+action, username, "failed")
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := findAccountUser(snapshot, username, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	flag := "-L"
	if action == "unlock" {
		flag = "-U"
	}
	if _, err := accountCommand("usermod", []string{flag, username}, 60*time.Second); err != nil {
		a.audit(r, "user_"+action, username, "failed")
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.audit(r, "user_"+action, username, "ok")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "username": username,
		"message": "The fixed usermod action completed; no password database content was read.",
	})
}

func (a *App) handleUserPassword(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 8192)
	if !ok {
		return
	}
	defer func() {
		delete(req, "password")
		delete(req, "password_confirm")
	}()
	username, err := accountLogin(req["username"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !confirmEquals(req, "SET PASSWORD "+username) {
		writeError(w, http.StatusBadRequest, "Exact password-change confirmation required")
		return
	}
	snapshot, err := accountSnapshotData()
	if err != nil {
		// Python lets snapshot failures escape to the generic 500 handler.
		writeError(w, http.StatusInternalServerError, "Request failed safely")
		return
	}
	if _, err := findAccountUser(snapshot, username, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	password, passwordIsString := req["password"].(string)
	repeated, repeatedIsString := req["password_confirm"].(string)
	if !passwordIsString || !repeatedIsString || password != repeated || password == "" {
		writeError(w, http.StatusBadRequest, "Enter the same non-empty password twice")
		return
	}
	for _, ch := range password {
		if ch > 127 {
			writeError(w, http.StatusBadRequest,
				"Password must use printable ASCII characters on this FFP target")
			return
		}
	}
	encoded := []byte(password)
	if len(encoded) > 256 {
		writeError(w, http.StatusBadRequest,
			"Password must be at most 256 printable ASCII characters and cannot contain a colon")
		return
	}
	for _, b := range encoded {
		if b < 32 || b > 126 || b == ':' {
			writeError(w, http.StatusBadRequest,
				"Password must be at most 256 printable ASCII characters and cannot contain a colon")
			return
		}
	}
	algorithm, _ := snapshot.Policy["password_algorithm"].(string)
	if algorithm == "DES" && len(encoded) > 8 {
		writeError(w, http.StatusBadRequest,
			"The configured NAS default is DES; refusing a password longer than eight characters because traditional DES may silently ignore the rest")
		return
	}
	if algorithm != "DES" && algorithm != "MD5" && algorithm != "SHA256" && algorithm != "SHA512" {
		writeError(w, http.StatusBadRequest,
			"Password encryption method is not a supported encrypted method in /etc/login.defs; no password was changed")
		return
	}
	// The secret travels only via stdin; runSecretInput wipes the buffer.
	secret := append([]byte(username+":"), encoded...)
	secret = append(secret, '\n')
	path := filepath.Join(accountBinDir, "chpasswd")
	if !regularExecutable(path) {
		for i := range secret {
			secret[i] = 0
		}
		writeError(w, http.StatusServiceUnavailable, "Target /ffp/sbin/chpasswd is unavailable")
		return
	}
	if err := runSecretInput([]string{path}, secret, 60*time.Second); err != nil {
		a.audit(r, "user_password", username, "failed")
		writeError(w, http.StatusInternalServerError,
			"chpasswd failed; the password was not logged or returned")
		return
	}
	a.audit(r, "user_password", username, "ok")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "username": username,
		"message": "Password sent through chpasswd stdin; it was not placed in argv or the audit log.",
	})
}

// handleUsersEnv preserves the Python contract: per-user environment
// persistence is a 501, after the demo-mode 423 check in dispatch order.
func (a *App) handleUsersEnv(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	writeError(w, http.StatusNotImplemented,
		"Per-user environment persistence and login loading are not established for this NAS; no environment file was changed.")
}
