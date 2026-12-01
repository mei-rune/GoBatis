package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/runner-mei/GoBatis/cmd/gobatis/goparser2/astutil"
)

// maxFingerprintFiles 是指纹最多统计多少个源文件。
//
// 超过就放弃缓存：宁可退回逐次解析，也不能把时间花在算指纹上，
// 或者因为漏看了某个文件而生成出错的代码。
const maxFingerprintFiles = 20000

// ParseSession 是一次生成所使用的解析上下文。
//
// 它会被多个任务复用（后台服务里），因此只有在源文件没变的时候才能沿用：
// 指纹一变，ParseCache 就把整个上下文丢掉重新解析。
type ParseSession struct {
	// Ctx 缓存已经解析过的 astutil.File，避免同一个包的源文件被反复解析。
	Ctx *astutil.Context

	cache *ParseCache
	key   string
}

func newSession() *ParseSession {
	return &ParseSession{Ctx: astutil.NewContext(nil)}
}

// Release 归还会话。dirty 表示解析状态可能已经被弄脏（生成过程中 panic），
// 这时要把缓存丢掉，避免脏状态被下一个任务复用。
func (s *ParseSession) Release(dirty bool) {
	if s == nil || s.cache == nil || !dirty {
		return
	}
	s.cache.drop(s)
}

// ParseCache 按工程缓存解析结果，让后台服务里的多个任务共用一次解析。
//
// 一个任务在同一个 ParseCache 上是串行执行的（后台服务会把任务排队），
// 因此缓存里的 ParseSession 不需要额外的并发保护。
type ParseCache struct {
	mu      sync.Mutex
	entries map[string]*cacheEntry
	max     int
	clock   int64
}

type cacheEntry struct {
	session     *ParseSession
	fingerprint string
	lastUsed    int64
}

// NewParseCache 创建缓存，max 是同时保留的工程数，<=0 表示不缓存。
func NewParseCache(max int) *ParseCache {
	return &ParseCache{
		entries: map[string]*cacheEntry{},
		max:     max,
	}
}

// Acquire 取得目标文件所属工程的会话；源文件有变化时会重新解析。
//
// 目标文件不属于任何工程、或者缓存被禁用时，返回一个只供本次使用的会话。
func (c *ParseCache) Acquire(targets []string) *ParseSession {
	if c == nil || c.max <= 0 {
		return newSession()
	}

	key := projectKey(targets)
	if key == "" {
		return newSession()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.clock++
	if entry, ok := c.entries[key]; ok {
		// 指纹在生成结束时才算出来；还没算出来的（上一次生成出错）不能复用。
		if entry.fingerprint != "" {
			if fingerprint, ok := fingerprintOf(entry.session.Ctx); ok && fingerprint == entry.fingerprint {
				entry.lastUsed = c.clock
				return entry.session
			}
		}

		// 指纹对不上：源文件改了、包里增删了文件，或者上一次生成没收尾
		log.Printf("[gobatis] 工程 %s 的解析结果不能复用，重新解析", key)
		delete(c.entries, key)
	}

	sess := &ParseSession{Ctx: astutil.NewContext(nil), cache: c, key: key}
	c.entries[key] = &cacheEntry{session: sess, lastUsed: c.clock}
	c.evictLocked()
	return sess
}

// Store 在生成结束后记录会话的指纹，下次 Acquire 时用它判断能不能复用。
func (c *ParseCache) Store(sess *ParseSession) {
	if sess == nil || sess.cache == nil {
		return
	}

	cache := sess.cache
	fingerprint, ok := fingerprintOf(sess.Ctx)
	if !ok {
		// 没解析出任何包，或者工程太大：这次的结果不值得存
		cache.drop(sess)
		return
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()

	entry, ok := cache.entries[sess.key]
	if !ok || entry.session != sess {
		return
	}
	entry.fingerprint = fingerprint
}

// Clear 丢掉所有缓存。
//
// 共享解析器生成时 panic，说明解析状态可能已经被弄脏，这时不能再让下一个
// 任务复用：全部丢掉，下次从头解析。
func (c *ParseCache) Clear() {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.entries) > 0 {
		log.Printf("[gobatis] 丢弃 %d 个工程的解析缓存", len(c.entries))
	}
	c.entries = map[string]*cacheEntry{}
}

// Len 返回当前缓存的工程数。
func (c *ParseCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// drop 丢掉一个会话所在的缓存项。
func (c *ParseCache) drop(sess *ParseSession) {
	if c == nil || sess == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[sess.key]
	if !ok || entry.session != sess {
		return
	}
	delete(c.entries, sess.key)
	log.Printf("[gobatis] 丢弃工程 %s 的解析缓存", sess.key)
}

func (c *ParseCache) evictLocked() {
	for len(c.entries) > c.max {
		var oldestKey string
		var oldest int64
		for key, entry := range c.entries {
			if oldestKey == "" || entry.lastUsed < oldest {
				oldestKey, oldest = key, entry.lastUsed
			}
		}
		if oldestKey == "" {
			return
		}
		delete(c.entries, oldestKey)
	}
}

// projectKey 计算目标文件集合所属的工程标识。
//
// 同一个工程里的任务共用一个上下文，所以「工程」的边界要够大：go.mod
// 所在目录、或者 .git 所在目录。两者都没有时退到包目录（复用少一些，
// 但至少是对的）。
func projectKey(targets []string) string {
	var roots []string
	seen := map[string]bool{}

	for _, name := range targets {
		abs, err := filepath.Abs(name)
		if err != nil {
			return ""
		}

		root := projectRoot(abs)
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		roots = append(roots, root)
	}

	if len(roots) == 0 {
		return ""
	}
	sort.Strings(roots)
	return strings.Join(roots, "\x00")
}

// projectRoot 找出一个源文件所属的工程根目录。
//
// 依次尝试：go.mod 所在目录（模块模式）、.git 所在目录（GOPATH 模式下的
// 仓库根目录），最后退到文件自己的包目录。
func projectRoot(absFilename string) string {
	if root := astutil.GetSrcRootPathByGOMOD(filepath.Dir(absFilename)); root != "" {
		return root
	}
	if root := repoRoot(filepath.Dir(absFilename)); root != "" {
		return root
	}
	return filepath.Dir(absFilename)
}

// repoRoot 向上找一个含 .git 的目录，作为工程根目录。
func repoRoot(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// fingerprintOf 算出解析上下文对应的指纹。
//
// 只统计上下文真正加载过的包：它们的目录清单和每个源文件的 (名字, 大小,
// mtime)。因此
//   - 任何一个参与解析的源文件被改过，指纹就变；
//   - 包里新增或者删掉源文件，目录清单变了，指纹也会变；
//   - 生成出来的文件（*.gobatis.go、*-gen.go）不参与解析，变化不影响指纹。
//
// 返回 false 表示这个上下文没有加载到任何包，或者工程大到不值得算指纹。
func fingerprintOf(ctx *astutil.Context) (string, bool) {
	if ctx == nil || len(ctx.Packages) == 0 {
		return "", false
	}

	pkgs := make([]*astutil.Package, 0, len(ctx.Packages))
	pkgs = append(pkgs, ctx.Packages...)
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].OSPath < pkgs[j].OSPath })

	hash := sha256.New()
	total := 0
	for _, pkg := range pkgs {
		if pkg == nil || pkg.OSPath == "" {
			continue
		}

		names, err := sourceFiles(pkg.OSPath)
		if err != nil {
			return "", false
		}

		fmt.Fprintf(hash, "pkg\x00%s\x00%s\n", pkg.ImportPath, pkg.OSPath)
		for _, name := range names {
			info, err := os.Stat(filepath.Join(pkg.OSPath, name))
			if err != nil {
				return "", false
			}
			fmt.Fprintf(hash, "%s\x00%d\x00%d\n", name, info.Size(), info.ModTime().UnixNano())
		}

		total += len(names)
		if total > maxFingerprintFiles {
			return "", false
		}
	}

	return hex.EncodeToString(hash.Sum(nil)), true
}

// sourceFiles 列出目录里会被解析的源文件，规则和 astutil 加载包时一致：
// 只要 .go，排除 _test.go、*.gobatis.go 和 *-gen.go。
func sourceFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if strings.ToLower(filepath.Ext(name)) != ".go" {
			continue
		}
		if strings.HasSuffix(name, "_test.go") ||
			strings.HasSuffix(name, ".gobatis.go") ||
			strings.HasSuffix(name, "-gen.go") {
			continue
		}

		names = append(names, name)
	}

	sort.Strings(names)
	return names, nil
}
