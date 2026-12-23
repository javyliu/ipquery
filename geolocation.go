package main

import (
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
)

const (
	sourceDBIP        = "dbip"
	sourceIP2Location = "ip2location"
	sourceIPWho       = "ipwho"
	sourceJSON        = "json"

	confidenceHigh       = "high"
	confidenceMedium     = "medium"
	confidenceLow        = "low"
	confidenceUnverified = "unverified"

	defaultWhoisBaseURL = "https://ipwho.is"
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

type cachedLocation struct {
	Location
	VerifiedAt string `json:"verified_at"`
}

// verificationCache 保存 ipwho.is 核验结果，供下次相同 IP 直接采用。
type verificationCache struct {
	mu    sync.Mutex
	path  string
	items map[string]cachedLocation
}

func loadVerificationCache(path string) *verificationCache {
	c := &verificationCache{path: path, items: make(map[string]cachedLocation)}
	if path == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("警告: 读取核验缓存 %s 失败: %v", path, err)
		}
		return c
	}
	if err := json.Unmarshal(data, &c.items); err != nil {
		log.Printf("警告: 解析核验缓存 %s 失败: %v，将使用空缓存", path, err)
		c.items = make(map[string]cachedLocation)
	}
	return c
}

func (c *verificationCache) get(ip string) (*Location, bool) {
	if c == nil || c.path == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.items[ip]
	if !ok {
		return nil, false
	}
	loc := entry.Location
	return &loc, true
}

func (c *verificationCache) set(ip string, loc Location) {
	if c == nil || c.path == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[ip] = cachedLocation{
		Location:   loc,
		VerifiedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := c.saveLocked(); err != nil {
		log.Printf("警告: 保存核验缓存 %s 失败: %v", c.path, err)
	}
}

// saveLocked 通过同目录临时文件 + 原子重命名写入，避免并发或中断导致 JSON 损坏。
func (c *verificationCache) saveLocked() error {
	data, err := json.MarshalIndent(c.items, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ipquery-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, c.path)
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
	var res geoResult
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

	res.Confidence, res.Discrepancies = crossValidate(ip2Raw, dbipRaw)
	res.Verified = res.Confidence == confidenceHigh

	// 1. 本地核验缓存优先，标记为 json
	if loc, ok := g.cache.get(addr.String()); ok {
		res.Location = *loc
		res.Source = sourceJSON
		return res
	}

	// 2. 国家或省份不一致时，通过 ipwho.is 在线核验并落盘，标记为 whois
	needsVerify := slices.Contains(res.Discrepancies, "country_code") ||
		slices.Contains(res.Discrepancies, "province")
	if needsVerify && g.verifier != nil {
		verified, err := g.verifier.Lookup(addr)
		if err != nil {
			log.Printf("警告: ipwho.is 核验 %s 失败: %v", addr, err)
		} else if verified != nil && !isLocationEmpty(*verified) {
			loc := localizeLocation(*verified)
			res.Location = loc
			res.Source = sourceIPWho
			g.cache.set(addr.String(), loc)
			return res
		}
	}

	// 3. 在线核验不可用或未触发时，回退到本地裁决规则
	countryConflict := slices.Contains(res.Discrepancies, "country_code")
	picked, source := g.selectSource(ip2Raw, dbipRaw, countryConflict)
	if picked == nil {
		return res
	}
	res.Source = source
	res.Location = localizeLocation(*picked)
	return res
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
