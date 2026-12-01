package main

import (
	"archive/zip"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var assets embed.FS

const version = "1.0.0"
const selfRepo = "jimjury/GitHub-Update-Manager"
const maxDownload int64 = 2 << 30

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

type Project struct {
	ID, Repo, Folder, Mode, Branch, Asset, Local, Remote, Status, Checked, Backup, Previous string
	Auto                                                                                    bool
	Interval                                                                                int
}
type State struct {
	Projects []Project
	Logs     []string
}
type Candidate struct {
	Version, URL, Name, Digest string
	Strip                      bool
}

var mu sync.Mutex
var state State
var dataDir, token, session string
var rateBlockedUntil time.Time
var httpClient = &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
	if len(via) > 8 {
		return errors.New("重定向过多")
	}
	if r.URL.Scheme != "https" {
		return errors.New("拒绝非 HTTPS 下载")
	}
	if r.URL.Hostname() != "api.github.com" {
		r.Header.Del("Authorization")
	}
	return nil
}}

func save() error {
	b, e := json.MarshalIndent(state, "", "  ")
	if e != nil {
		return e
	}
	f := filepath.Join(dataDir, "state.json")
	if e = os.WriteFile(f+".tmp", b, 0600); e != nil {
		return e
	}
	return os.Rename(f+".tmp", f)
}
func logmsg(s string) {
	state.Logs = append([]string{time.Now().Format("01-02 15:04:05") + "  " + s}, state.Logs...)
	if len(state.Logs) > 200 {
		state.Logs = state.Logs[:200]
	}
}
func request(u string, auth bool) (*http.Response, error) {
	r, e := http.NewRequest("GET", u, nil)
	if e != nil {
		return nil, e
	}
	r.Header.Set("User-Agent", "GitHub-Update-Manager/"+version)
	if auth && r.URL.Hostname() == "api.github.com" {
		r.Header.Set("Accept", "application/vnd.github+json")
		r.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
	}
	return httpClient.Do(r)
}

type APIError struct {
	Code    int
	Message string
}

func (e APIError) Error() string { return e.Message }
func api(path string, out any) error {
	if time.Now().Before(rateBlockedUntil) {
		return APIError{429, "API 暂停请求至 " + rateBlockedUntil.Format("15:04:05") + "，避免触发连续限流"}
	}
	r, e := request("https://api.github.com/"+path, true)
	if e != nil {
		return e
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		m := fmt.Sprintf("HTTP %d", r.StatusCode)
		switch r.StatusCode {
		case 401:
			m += "：Token 无效或过期"
		case 403, 429:
			m += "：限流或权限不足；请检查 Token / 降低频率"
			if r.StatusCode == 429 {
				rateBlockedUntil = time.Now().Add(time.Minute)
			}
			if x := r.Header.Get("Retry-After"); x != "" {
				m += "，建议等待 " + x + " 秒"
				if secs, e := strconv.ParseInt(x, 10, 64); e == nil && secs > 0 {
					rateBlockedUntil = time.Now().Add(time.Duration(secs) * time.Second)
				}
			}
			if x := r.Header.Get("X-RateLimit-Remaining"); x == "0" {
				m += "，API 额度已用完"
				if t := r.Header.Get("X-RateLimit-Reset"); t != "" {
					m += "（重置时间戳 " + t + "）"
					if ts, e := strconv.ParseInt(t, 10, 64); e == nil {
						rateBlockedUntil = time.Unix(ts, 0).Add(time.Second)
					}
				}
			}
		case 404:
			m += "：仓库、分支、Release 不存在，或私有仓库权限不足"
		}
		return APIError{r.StatusCode, m}
	}
	return json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(out)
}
func is404(e error) bool { var a APIError; return errors.As(e, &a) && a.Code == 404 }
func candidate(p Project) (Candidate, error) {
	base := "repos/" + p.Repo
	var meta struct {
		Default string `json:"default_branch"`
	}
	if e := api(base, &meta); e != nil {
		return Candidate{}, e
	}
	if p.Mode != "branch" {
		var rel struct {
			Tag    string `json:"tag_name"`
			Assets []struct {
				Name   string
				URL    string `json:"browser_download_url"`
				Digest string
			}
		}
		e := api(base+"/releases/latest", &rel)
		if e == nil {
			for _, a := range rel.Assets {
				if a.Name == p.Asset {
					return Candidate{rel.Tag, a.URL, a.Name, a.Digest, false}, nil
				}
			}
			if p.Mode == "release" || p.Asset != "" {
				return Candidate{}, errors.New("Release 中未找到指定附件；请填写准确的 ZIP/EXE 文件名")
			}
		} else if !is404(e) || p.Mode == "release" || p.Asset != "" {
			return Candidate{}, e
		}
	}
	b := p.Branch
	if b == "" {
		b = meta.Default
	}
	var c struct{ SHA string }
	if e := api(base+"/commits/"+url.PathEscape(b), &c); e != nil {
		return Candidate{}, e
	}
	if c.SHA == "" {
		return Candidate{}, errors.New("没有提交")
	}
	return Candidate{c.SHA, "https://codeload.github.com/" + p.Repo + "/zip/" + c.SHA, "source.zip", "", true}, nil
}
func check(p *Project) {
	p.Checked = time.Now().Format(time.RFC3339)
	c, e := candidate(*p)
	if e != nil {
		p.Status = e.Error()
		p.Remote = ""
		logmsg(p.Repo + " 检测失败：" + p.Status)
		return
	}
	p.Remote = c.Version
	if p.Local == "" {
		p.Status = "未建立本地版本"
	} else if p.Local == p.Remote {
		p.Status = "已是最新"
	} else {
		p.Status = "版本不同，可更新"
	}
	logmsg(p.Repo + "：" + p.Status)
}
func download(c Candidate, dir string) (string, error) {
	u, e := url.Parse(c.URL)
	if e != nil || u.Scheme != "https" || (u.Hostname() != "github.com" && u.Hostname() != "codeload.github.com") {
		return "", errors.New("不受信任的下载地址")
	}
	if filepath.Base(c.Name) != c.Name || strings.ContainsAny(c.Name, `\/:`) {
		return "", errors.New("非法文件名")
	}
	r, e := request(c.URL, false)
	if e != nil {
		return "", e
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return "", fmt.Errorf("下载 HTTP %d；检查公开附件地址或网络，私有附件下载暂不支持", r.StatusCode)
	}
	f, e := os.Create(filepath.Join(dir, c.Name))
	if e != nil {
		return "", e
	}
	h := sha256.New()
	n, e := io.Copy(io.MultiWriter(f, h), io.LimitReader(r.Body, maxDownload+1))
	ce := f.Close()
	if e != nil {
		return "", e
	}
	if ce != nil {
		return "", ce
	}
	if n == 0 || n > maxDownload || (r.ContentLength >= 0 && n != r.ContentLength) {
		return "", errors.New("文件长度异常或超过 2 GiB")
	}
	if c.Digest != "" && !strings.EqualFold(c.Digest, "sha256:"+hex.EncodeToString(h.Sum(nil))) {
		return "", errors.New("SHA-256 校验失败")
	}
	return f.Name(), nil
}
func safePath(root, name string) (string, error) {
	if strings.ContainsAny(name, "\\:") || strings.HasPrefix(name, "/") {
		return "", errors.New("不安全的 ZIP 路径")
	}
	p := filepath.Join(root, filepath.FromSlash(name))
	r, e := filepath.Rel(root, p)
	if e != nil || r == ".." || strings.HasPrefix(r, ".."+string(os.PathSeparator)) {
		return "", errors.New("ZIP 路径越界")
	}
	return p, nil
}
func unpack(file, dir string, strip bool) error {
	z, e := zip.OpenReader(file)
	if e != nil {
		return e
	}
	defer z.Close()
	var total uint64
	for _, f := range z.File {
		n := f.Name
		if strip {
			a := strings.SplitN(n, "/", 2)
			if len(a) < 2 || a[1] == "" {
				continue
			}
			n = a[1]
		}
		p, e := safePath(dir, n)
		if e != nil {
			return e
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return errors.New("ZIP 含符号链接")
		}
		if f.FileInfo().IsDir() {
			if e = os.MkdirAll(p, 0755); e != nil {
				return e
			}
			continue
		}
		total += f.UncompressedSize64
		if total > 4<<30 {
			return errors.New("解压超过 4 GiB")
		}
		if e = os.MkdirAll(filepath.Dir(p), 0755); e != nil {
			return e
		}
		r, e := f.Open()
		if e != nil {
			return e
		}
		w, e := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
		if e != nil {
			r.Close()
			return e
		}
		_, e = io.Copy(w, io.LimitReader(r, int64(f.UncompressedSize64)+1))
		r.Close()
		ce := w.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
	}
	return nil
}
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("本地目录存在链接，拒绝自动替换")
		}
		rel, e := filepath.Rel(src, path)
		if e != nil {
			return e
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		if !d.Type().IsRegular() {
			return errors.New("不支持特殊文件")
		}
		r, e := os.Open(path)
		if e != nil {
			return e
		}
		defer r.Close()
		w, e := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
		if e != nil {
			return e
		}
		_, e = io.Copy(w, r)
		ce := w.Close()
		if e != nil {
			return e
		}
		return ce
	})
}
func under(a, b string) bool {
	r, e := filepath.Rel(a, b)
	return e == nil && (r == "." || (r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator))))
}
func validateFolder(s string) (string, error) {
	if !filepath.IsAbs(s) {
		return "", errors.New("请选择绝对路径的独立项目目录")
	}
	p := filepath.Clean(s)
	if filepath.Dir(p) == p {
		return "", errors.New("不能使用磁盘根目录")
	}
	home, _ := os.UserHomeDir()
	exe, _ := os.Executable()
	for _, x := range []string{home, dataDir, filepath.Dir(exe), os.Getenv("SystemRoot"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if x != "" && (under(p, x) || (x != home && under(x, p))) {
			return "", errors.New("不能覆盖系统、用户根目录或更新器自身目录")
		}
	}
	for q := p; filepath.Dir(q) != q; q = filepath.Dir(q) {
		if info, e := os.Lstat(q); e == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("拒绝链接目录")
		}
	}
	return p, nil
}
func update(p *Project) error {
	folder, e := validateFolder(p.Folder)
	if e != nil {
		return e
	}
	c, e := candidate(*p)
	if e != nil {
		return e
	}
	if c.Version == p.Local {
		return errors.New("已是当前版本")
	}
	if e = os.MkdirAll(filepath.Dir(folder), 0755); e != nil {
		return e
	}
	tmp, e := os.MkdirTemp(filepath.Dir(folder), ".gum-stage-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(tmp)
	file, e := download(c, tmp)
	if e != nil {
		return e
	}
	next := filepath.Join(tmp, "next")
	if e = os.Mkdir(next, 0755); e != nil {
		return e
	}
	exists := false
	if i, e := os.Stat(folder); e == nil {
		if !i.IsDir() {
			return errors.New("本地路径不是目录")
		}
		exists = true
		if _, ge := os.Stat(filepath.Join(folder, ".git")); ge == nil {
			return errors.New("检测到 Git 工作区；请使用独立的 ZIP 部署目录，避免破坏 Git 状态")
		}
		if e = copyTree(folder, next); e != nil {
			return e
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	switch strings.ToLower(filepath.Ext(c.Name)) {
	case ".zip":
		e = unpack(file, next, c.Strip)
	case ".exe":
		e = copyTreeSingle(file, filepath.Join(next, c.Name))
	default:
		e = errors.New("仅支持 ZIP 或 EXE 附件")
	}
	if e != nil {
		return e
	}
	backup := ""
	if exists {
		backup = folder + ".gum-backup-" + time.Now().Format("20060102-150405.000000000")
		if e = os.Rename(folder, backup); e != nil {
			return fmt.Errorf("旧目录无法移动，请关闭正在使用的软件：%w", e)
		}
	}
	if e = os.Rename(next, folder); e != nil {
		if exists {
			if re := os.Rename(backup, folder); re != nil {
				return fmt.Errorf("替换失败，自动恢复失败；备份位于 %s：%v", backup, re)
			}
		}
		return e
	}
	p.Previous = p.Local
	p.Backup = backup
	p.Local = c.Version
	p.Remote = c.Version
	p.Status = "更新完成"
	return nil
}
func copyTreeSingle(src, dst string) error {
	r, e := os.Open(src)
	if e != nil {
		return e
	}
	defer r.Close()
	w, e := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if e != nil {
		return e
	}
	_, e = io.Copy(w, r)
	ce := w.Close()
	if e != nil {
		return e
	}
	return ce
}
func rollback(p *Project) error {
	folder, e := validateFolder(p.Folder)
	if e != nil {
		return e
	}
	if p.Backup == "" || !strings.HasPrefix(p.Backup, folder+".gum-backup-") {
		return errors.New("没有可恢复备份")
	}
	old := folder + ".gum-displaced-" + time.Now().Format("20060102-150405.000000000")
	if e = os.Rename(folder, old); e != nil {
		return e
	}
	if e = os.Rename(p.Backup, folder); e != nil {
		if re := os.Rename(old, folder); re != nil {
			return fmt.Errorf("恢复失败，请手动恢复 %s：%v", old, re)
		}
		return e
	}
	p.Backup = ""
	p.Local = p.Previous
	p.Status = "已回滚"
	return nil
}
func newer(a, b string) bool {
	x := strings.Split(strings.TrimPrefix(a, "v"), ".")
	y := strings.Split(strings.TrimPrefix(b, "v"), ".")
	if len(x) != 3 || len(y) != 3 {
		return false
	}
	cmp := 0
	for i := 0; i < 3; i++ {
		u, e := strconv.Atoi(x[i])
		v, f := strconv.Atoi(y[i])
		if e != nil || f != nil || u < 0 || v < 0 {
			return false
		}
		if cmp == 0 && u != v {
			if u > v {
				cmp = 1
			} else {
				cmp = -1
			}
		}
	}
	return cmp > 0
}
func selfCheck() (Candidate, error) {
	return candidate(Project{Repo: selfRepo, Mode: "release", Asset: "GitHub-Update-Manager.exe"})
}
func selfUpdate() error {
	if runtime.GOOS != "windows" {
		return errors.New("仅 Windows 支持自身更新")
	}
	c, e := selfCheck()
	if e != nil {
		return e
	}
	if !newer(c.Version, version) {
		return errors.New("未发现更高的正式版本")
	}
	if !strings.HasPrefix(c.Digest, "sha256:") {
		return errors.New("自身更新要求 GitHub Release 提供 SHA-256 digest")
	}
	tmp, e := os.MkdirTemp(dataDir, "self-")
	if e != nil {
		return e
	}
	f, e := download(c, tmp)
	if e != nil {
		return e
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	script := `param($old,$new,$pidToWait) $ErrorActionPreference='Stop'; Wait-Process -Id $pidToWait -ErrorAction SilentlyContinue; $bak=$old+'.previous'; Copy-Item -LiteralPath $old -Destination $bak -Force; try { Copy-Item -LiteralPath $new -Destination $old -Force; Start-Process -FilePath $old } catch { Copy-Item -LiteralPath $bak -Destination $old -Force; Start-Process -FilePath $old; throw }`
	ps := filepath.Join(tmp, "replace.ps1")
	if e = os.WriteFile(ps, []byte(script), 0600); e != nil {
		return e
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", ps, exe, f, fmt.Sprint(os.Getpid()))
	if e = cmd.Start(); e != nil {
		return e
	}
	go func() { time.Sleep(time.Second); os.Exit(0) }()
	return nil
}
func randomID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func scheduler() {
	for range time.Tick(time.Minute) {
		mu.Lock()
		for i := range state.Projects {
			p := &state.Projects[i]
			t, _ := time.Parse(time.RFC3339, p.Checked)
			if p.Auto && time.Since(t) >= time.Duration(p.Interval)*time.Minute {
				check(p)
			}
		}
		_ = save()
		mu.Unlock()
	}
}

type Command struct {
	Action  string
	Project Project
	IDs     []string
	Token   string
}

func handler(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Host, "127.0.0.1:") {
		http.Error(w, "Forbidden", 403)
		return
	}
	if r.URL.Path == "/" {
		if r.URL.Query().Get("key") != session {
			http.Error(w, "Forbidden", 403)
			return
		}
		b, _ := assets.ReadFile("index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(b)
		return
	}
	if r.URL.Path != "/api" || r.Method != "POST" || r.Header.Get("X-Session") != session {
		http.Error(w, "Forbidden", 403)
		return
	}
	var cmd Command
	if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&cmd); e != nil {
		http.Error(w, "Bad request", 400)
		return
	}
	mu.Lock()
	defer mu.Unlock()
	var err error
	msg := ""
	switch cmd.Action {
	case "state":
	case "token":
		token = strings.TrimSpace(cmd.Token)
		rateBlockedUntil = time.Time{}
		msg = "Token 已设置（仅当前运行有效）"
	case "add":
		p := cmd.Project
		p.Repo = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(p.Repo), "https://github.com/"), ".git")
		p.Repo = strings.Trim(p.Repo, "/")
		if !repoPattern.MatchString(p.Repo) || strings.HasPrefix(p.Repo, ".") || strings.HasSuffix(p.Repo, "/.") || strings.HasSuffix(p.Repo, "/..") {
			err = errors.New("仓库格式应为 owner/repo")
			break
		}
		p.Folder, err = validateFolder(p.Folder)
		if err != nil {
			break
		}
		if p.Mode != "auto" && p.Mode != "branch" && p.Mode != "release" {
			err = errors.New("未知模式")
			break
		}
		if p.Mode == "release" && p.Asset == "" {
			err = errors.New("Release 模式必须指定附件名")
			break
		}
		if p.Interval < 15 {
			p.Interval = 15
		}
		for _, q := range state.Projects {
			if q.ID != p.ID && (under(q.Folder, p.Folder) || under(p.Folder, q.Folder)) {
				err = errors.New("项目目录不能重叠")
			}
		}
		if err != nil {
			break
		}
		found := false
		for i, q := range state.Projects {
			if q.ID == p.ID {
				if q.Repo == p.Repo && q.Folder == p.Folder && q.Mode == p.Mode && q.Branch == p.Branch && q.Asset == p.Asset {
					p.Local = q.Local
					p.Backup = q.Backup
					p.Previous = q.Previous
				}
				state.Projects[i] = p
				found = true
			}
		}
		if !found {
			p.ID = randomID()
			state.Projects = append(state.Projects, p)
		}
	case "selfcheck":
		var c Candidate
		c, err = selfCheck()
		if err == nil {
			msg = "当前 v" + version + "；远程 " + c.Version
		}
	case "selfupdate":
		err = selfUpdate()
		msg = "已启动独立替换程序"
	case "exit":
		go func() { time.Sleep(time.Second); os.Exit(0) }()
	default:
		for _, id := range cmd.IDs {
			for i := 0; i < len(state.Projects); i++ {
				p := &state.Projects[i]
				if p.ID != id {
					continue
				}
				switch cmd.Action {
				case "check":
					check(p)
				case "baseline":
					if p.Remote != "" {
						p.Local = p.Remote
						p.Status = "已手动登记版本"
					}
				case "update":
					if e := update(p); e != nil {
						p.Status = e.Error()
					}
					logmsg(p.Repo + "：" + p.Status)
				case "rollback":
					if e := rollback(p); e != nil {
						p.Status = e.Error()
					}
					logmsg(p.Repo + "：" + p.Status)
				case "remove":
					state.Projects = append(state.Projects[:i], state.Projects[i+1:]...)
				default:
					err = errors.New("未知命令")
				}
				break
			}
		}
	}
	if cmd.Action != "state" {
		if e := save(); e != nil && err == nil {
			err = e
		}
	}
	if err != nil {
		msg = err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"state": state, "message": msg, "version": version})
}
func main() {
	cfg, e := os.UserConfigDir()
	if e != nil {
		panic(e)
	}
	dataDir = filepath.Join(cfg, "GitHub-Update-Manager")
	if e = os.MkdirAll(dataDir, 0700); e != nil {
		panic(e)
	}
	if b, e := os.ReadFile(filepath.Join(dataDir, "state.json")); e == nil {
		if e = json.Unmarshal(b, &state); e != nil {
			panic(e)
		}
	}
	token = os.Getenv("GITHUB_TOKEN")
	session = randomID()
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		panic(e)
	}
	u := "http://" + l.Addr().String() + "/?key=" + session
	fmt.Println(u)
	if os.Getenv("GUM_NO_BROWSER") == "" {
		if runtime.GOOS == "windows" {
			exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", u).Start()
		} else {
			exec.Command("xdg-open", u).Start()
		}
	}
	go scheduler()
	http.Serve(l, http.HandlerFunc(handler))
}
