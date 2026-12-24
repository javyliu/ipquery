package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang"
	"github.com/pg9182/ip2x"
	_ "modernc.org/sqlite"
)

const (
	sourceDBIP        = "dbip"
	sourceIP2Location = "ip2location"
	sourceIPWho       = "ipwho"
	sourceCache       = "cache"

	confidenceHigh       = "high"
	confidenceMedium     = "medium"
	confidenceLow        = "low"
	confidenceUnverified = "unverified"

	defaultDataDir    = "./ipdata"
	defaultDBPath     = defaultDataDir + "/IP2LOCATION-LITE-DB11.BIN"
	defaultMMDBPath   = defaultDataDir + "/dbip-city-lite.mmdb"
	defaultLocalePath = defaultDataDir + "/zh-CN.json"

	defaultWhoisBaseURL   = "https://ipwho.is"
	defaultWhoisCachePath = defaultDataDir + "/ipquery_whois.db"
	defaultWhoisTimeout   = 3 * time.Second
)

// Location 表示一个数据源返回的原始地理位置信息（未经本地化）。
type Location struct {
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	Region      string `json:"province"`
	City        string `json:"city"`
}

// geoResult 是交叉验证后的完整结果。
type geoResult struct {
	Location      Location
	Verified      bool
	Confidence    string
	Source        string
	Discrepancies []string
}

// dbipCityRecord 对应 DB-IP City Lite MMDB 的 City 记录结构。
type dbipCityRecord struct {
	Country struct {
		ISOCode string            `maxminddb:"iso_code"`
		Names   map[string]string `maxminddb:"names"`
	} `maxminddb:"country"`
	Subdivisions []struct {
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
	City struct {
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"city"`
}

// remoteVerifier 远程核验接口，便于测试时注入 mock。
type remoteVerifier interface {
	Lookup(addr netip.Addr) (*Location, error)
}

// whoisVerifier 通过 ipwho.is 获取权威位置用于解决本地库不一致。
type whoisVerifier struct {
	baseURL string
	client  *http.Client
}

func newWhoisVerifier(timeout time.Duration) *whoisVerifier {
	return &whoisVerifier{
		baseURL: defaultWhoisBaseURL,
		client:  &http.Client{Timeout: timeout},
	}
}

func (v *whoisVerifier) Lookup(addr netip.Addr) (*Location, error) {
	url := fmt.Sprintf("%s/%s?fields=country_code,region,city", v.baseURL, addr.String())
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ipwho.is 返回 HTTP %d", resp.StatusCode)
	}

	var payload struct {
		Success     *bool  `json:"success"`
		Message     string `json:"message"`
		CountryCode string `json:"country_code"`
		Region      string `json:"region"`
		City        string `json:"city"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	// 使用 fields 参数时响应不含 success 字段，仅在显式返回 false 时判为失败
	if payload.Success != nil && !*payload.Success {
		return nil, fmt.Errorf("ipwho.is 返回 success=false: %s", payload.Message)
	}
	loc := Location{
		CountryCode: strings.ToUpper(strings.TrimSpace(payload.CountryCode)),
		Region:      strings.TrimSpace(payload.Region),
		City:        strings.TrimSpace(payload.City),
	}
	if isLocationEmpty(loc) {
		return nil, fmt.Errorf("ipwho.is 未返回有效位置")
	}
	return &loc, nil
}

// cachedLocation 保存 ipwho.is 核验结果及当时的交叉验证元数据，
// 使缓存命中时即使跳过双库查询也能返回一致的 verified / confidence / discrepancies。
type cachedLocation struct {
	Location
	Verified      bool     `json:"verified"`
	Confidence    string   `json:"confidence"`
	Discrepancies []string `json:"discrepancies,omitempty"`
	VerifiedAt    string   `json:"verified_at"`
}

const createCacheTableSQL = `
CREATE TABLE IF NOT EXISTS verification_cache (
	ip TEXT PRIMARY KEY,
	country TEXT NOT NULL,
	country_code TEXT NOT NULL,
	province TEXT NOT NULL,
	city TEXT NOT NULL,
	verified INTEGER NOT NULL,
	confidence TEXT NOT NULL,
	discrepancies TEXT NOT NULL DEFAULT '',
	verified_at TEXT NOT NULL
)`

const upsertCacheSQL = `
INSERT INTO verification_cache
	(ip, country, country_code, province, city, verified, confidence, discrepancies, verified_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(ip) DO UPDATE SET
	country = excluded.country,
	country_code = excluded.country_code,
	province = excluded.province,
	city = excluded.city,
	verified = excluded.verified,
	confidence = excluded.confidence,
	discrepancies = excluded.discrepancies,
	verified_at = excluded.verified_at`

// verificationCache 是「内存热读 + SQLite 持久化」两级缓存：
// 查询只读内存 map（O(1)，无磁盘 I/O）；新增核验结果增量写入 SQLite（WAL 模式，多进程安全）。
type verificationCache struct {
	mu    sync.RWMutex
	db    *sql.DB
	items map[string]cachedLocation
}

func loadVerificationCache(path string) *verificationCache {
	c := &verificationCache{items: make(map[string]cachedLocation)}
	if path == "" {
		return c
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Printf("警告: 创建核验缓存目录失败: %v，将使用内存缓存", err)
		return c
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		log.Printf("警告: 打开核验缓存 %s 失败: %v，将使用内存缓存", path, err)
		return c
	}
	for _, pragma := range []string{"PRAGMA journal_mode=WAL;", "PRAGMA busy_timeout=5000;"} {
		if _, err := db.Exec(pragma); err != nil {
			log.Printf("警告: 设置缓存参数失败 (%s): %v", pragma, err)
		}
	}
	if _, err := db.Exec(createCacheTableSQL); err != nil {
		log.Printf("警告: 初始化核验缓存表失败: %v，将使用内存缓存", err)
		_ = db.Close()
		return c
	}
	c.db = db

	rows, err := db.Query(`SELECT ip, country, country_code, province, city, verified, confidence, discrepancies, verified_at FROM verification_cache`)
	if err != nil {
		log.Printf("警告: 读取核验缓存失败: %v", err)
		return c
	}
	defer rows.Close()
	for rows.Next() {
		var ip, discrepancies string
		var verified int
		var entry cachedLocation
		if err := rows.Scan(&ip, &entry.Country, &entry.CountryCode, &entry.Region, &entry.City,
			&verified, &entry.Confidence, &discrepancies, &entry.VerifiedAt); err != nil {
			log.Printf("警告: 解析核验缓存行失败: %v", err)
			continue
		}
		entry.Verified = verified != 0
		if discrepancies != "" {
			_ = json.Unmarshal([]byte(discrepancies), &entry.Discrepancies)
		}
		c.items[ip] = entry
	}
	return c
}

func (c *verificationCache) get(ip string) (*cachedLocation, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.items[ip]
	if !ok {
		return nil, false
	}
	return &entry, true
}

func (c *verificationCache) set(ip string, res geoResult) {
	if c == nil {
		return
	}
	entry := cachedLocation{
		Location:      res.Location,
		Verified:      res.Verified,
		Confidence:    res.Confidence,
		Discrepancies: res.Discrepancies,
		VerifiedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[ip] = entry
	if c.db == nil {
		return
	}
	if _, err := c.db.Exec(upsertCacheSQL, ip, entry.Country, entry.CountryCode, entry.Region, entry.City,
		boolToInt(entry.Verified), entry.Confidence, encodeDiscrepancies(entry.Discrepancies), entry.VerifiedAt); err != nil {
		log.Printf("警告: 保存核验缓存 %s 失败: %v", ip, err)
	}
}

func (c *verificationCache) close() error {
	if c == nil || c.db == nil {
		return nil
	}
	return c.db.Close()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func encodeDiscrepancies(d []string) string {
	if len(d) == 0 {
		return ""
	}
	b, _ := json.Marshal(d)
	return string(b)
}

// geoResolver 组合 IP2Location 与 DB-IP 两个数据源进行交叉验证，
// 在国家或省份不一致时通过 ipwho.is 核验并缓存结果。
type geoResolver struct {
	ip2DB    *ip2x.DB
	mmdb     *maxminddb.Reader
	primary  string
	locale   string
	verifier remoteVerifier
	cache    *verificationCache
}

func (g *geoResolver) resolve(addr netip.Addr) geoResult {
	// 0. 严格缓存优先：每次查询入口先检测内存缓存，命中直接返回，跳过双库查询与在线核验。
	if c, ok := g.cache.get(addr.String()); ok {
		return geoResult{
			Location:      localizeLocation(c.Location),
			Verified:      c.Verified,
			Confidence:    c.Confidence,
			Source:        sourceCache,
			Discrepancies: c.Discrepancies,
		}
	}

	ip2Raw, dbipRaw := g.lookupLocal(addr)
	res := geoResult{}
	res.Confidence, res.Discrepancies = crossValidate(ip2Raw, dbipRaw)
	res.Verified = res.Confidence == confidenceHigh

	// 1. 国家或省份不一致时，通过 ipwho.is 在线核验并落盘，标记为 ipwho
	needsVerify := slices.Contains(res.Discrepancies, "country_code") ||
		slices.Contains(res.Discrepancies, "province")
	verifyFailed := false
	if needsVerify && g.verifier != nil {
		verified, err := g.verifier.Lookup(addr)
		switch {
		case err != nil:
			verifyFailed = true
			log.Printf("警告: ipwho.is 核验 %s 失败: %v", addr, err)
		case verified != nil && !isLocationEmpty(*verified):
			res.Location = localizeLocation(*verified)
			res.Source = sourceIPWho
			g.cache.set(addr.String(), res)
			return res
		default:
			verifyFailed = true
		}
	}

	// 2. 在线核验报错时优先采用 -primary 结果（source 为实际来源 dbip / ip2location）；
	// 未启用或未触发在线核验时沿用本地裁决规则（国家冲突取 IP2Location）
	countryConflict := !verifyFailed && slices.Contains(res.Discrepancies, "country_code")
	picked, source := g.selectSource(ip2Raw, dbipRaw, countryConflict)
	if picked == nil {
		return res
	}
	res.Source = source
	res.Location = localizeLocation(*picked)
	return res
}

// lookupLocal 查询两份本地数据库（均为微秒级），任一失败仅记录警告。
func (g *geoResolver) lookupLocal(addr netip.Addr) (*Location, *Location) {
	var ip2Raw, dbipRaw *Location
	if g.ip2DB != nil {
		loc, err := g.lookupIP2Location(addr)
		if err != nil {
			log.Printf("警告: IP2Location 查询 %s 失败: %v", addr, err)
		} else {
			ip2Raw = loc
		}
	}
	if g.mmdb != nil {
		loc, err := g.lookupDBIP(addr)
		if err != nil {
			log.Printf("警告: DB-IP 查询 %s 失败: %v", addr, err)
		} else {
			dbipRaw = loc
		}
	}
	return ip2Raw, dbipRaw
}

// lookupIP2Location 查询 IP2Location BIN 数据库。
// ip2x.LookupString 会吞掉解析错误，且该 Lite 库仅含 IPv4 数据，
// 因此这里显式校验地址族，避免 IPv6 查询读到错误偏移的脏数据。
func (g *geoResolver) lookupIP2Location(addr netip.Addr) (*Location, error) {
	a := addr
	if a.Is4In6() {
		a = a.Unmap()
	}
	if !a.Is4() && !g.ip2DB.HasIPv6() {
		return nil, nil
	}

	r, err := g.ip2DB.Lookup(a)
	if err != nil {
		return nil, err
	}
	loc := Location{
		CountryCode: strings.ToUpper(cleanIP2Field(getStringOrEmpty(r, ip2x.CountryCode))),
		Country:     cleanIP2Field(getStringOrEmpty(r, ip2x.CountryName)),
		Region:      cleanIP2Field(getStringOrEmpty(r, ip2x.Region)),
		City:        cleanIP2Field(getStringOrEmpty(r, ip2x.City)),
	}
	if isLocationEmpty(loc) {
		return nil, nil
	}
	return &loc, nil
}

// cleanIP2Field 将 IP2Location 用于占位未知值的 "-" 归一化为空字符串。
func cleanIP2Field(s string) string {
	s = strings.TrimSpace(s)
	if s == "-" {
		return ""
	}
	return s
}

// lookupDBIP 查询 DB-IP City Lite MMDB（同时支持 IPv4 / IPv6）。
func (g *geoResolver) lookupDBIP(addr netip.Addr) (*Location, error) {
	var rec dbipCityRecord
	if err := g.mmdb.Lookup(net.IP(addr.AsSlice()), &rec); err != nil {
		return nil, err
	}
	region := ""
	if len(rec.Subdivisions) > 0 {
		region = rec.Subdivisions[0].Names["en"]
	}
	loc := Location{
		CountryCode: strings.ToUpper(strings.TrimSpace(rec.Country.ISOCode)),
		Country:     rec.Country.Names[g.locale],
		Region:      region,
		City:        rec.City.Names["en"],
	}
	if isLocationEmpty(loc) {
		return nil, nil
	}
	return &loc, nil
}

// selectSource 按主数据源优先策略选取最终输出；主源无结果时自动回退到另一数据源。
// 国家码冲突时以 IP2Location 为准，不受 -primary 影响；其余情况优先 DB-IP。
func (g *geoResolver) selectSource(ip2, dbip *Location, countryConflict bool) (*Location, string) {
	if countryConflict && ip2 != nil {
		return ip2, sourceIP2Location
	}
	if g.primary == sourceIP2Location {
		if ip2 != nil {
			return ip2, sourceIP2Location
		}
		if dbip != nil {
			return dbip, sourceDBIP
		}
		return nil, ""
	}
	if dbip != nil {
		return dbip, sourceDBIP
	}
	if ip2 != nil {
		return ip2, sourceIP2Location
	}
	return nil, ""
}

// crossValidate 基于原始英文名称与 ISO 国家码比对两个数据源。
// high   : 国家、省、市完全一致
// medium : 国家一致，但省或市存在差异
// low    : 国家不一致
// unverified: 仅有一个数据源有结果，无法交叉验证
func crossValidate(ip2, dbip *Location) (string, []string) {
	if ip2 == nil || dbip == nil {
		return confidenceUnverified, nil
	}
	var discrepancies []string
	if !strings.EqualFold(ip2.CountryCode, dbip.CountryCode) {
		discrepancies = append(discrepancies, "country_code")
	}
	if normalizeName(ip2.Region) != normalizeName(dbip.Region) {
		discrepancies = append(discrepancies, "province")
	}
	if normalizeName(ip2.City) != normalizeName(dbip.City) {
		discrepancies = append(discrepancies, "city")
	}
	if len(discrepancies) == 0 {
		return confidenceHigh, nil
	}
	if !strings.EqualFold(ip2.CountryCode, dbip.CountryCode) {
		return confidenceLow, discrepancies
	}
	return confidenceMedium, discrepancies
}

func normalizeName(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func isLocationEmpty(l Location) bool {
	return l.CountryCode == "" && l.Country == "" && l.Region == "" && l.City == ""
}

func localizeLocation(l Location) Location {
	country := localize("country_name", l.CountryCode)
	if country == l.CountryCode && l.Country != "" {
		// zh-CN.json 缺少该国家码时，回退到 DB-IP 自带的本地化国家名
		country = l.Country
	}
	return Location{
		Country:     country,
		CountryCode: l.CountryCode,
		Region:      localizeRegion(l.Region),
		City:        localize("city_name", l.City),
	}
}

// localizeRegion 对 ipwho.is 等来源常带的 " Sheng"/" Province"/" State" 后缀做去后缀兜底匹配。
func localizeRegion(name string) string {
	if v := localize("region_name", name); v != name {
		return v
	}
	lower := strings.ToLower(name)
	for _, suffix := range []string{" sheng", " province", " state"} {
		if strings.HasSuffix(lower, suffix) {
			trimmed := name[:len(name)-len(suffix)]
			if v := localize("region_name", trimmed); v != trimmed {
				return v
			}
		}
	}
	return name
}
