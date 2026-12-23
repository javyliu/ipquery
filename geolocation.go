package main

import (
	"log"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/oschwald/maxminddb-golang"
	"github.com/pg9182/ip2x"
)

const (
	sourceDBIP        = "dbip"
	sourceIP2Location = "ip2location"

	confidenceHigh       = "high"
	confidenceMedium     = "medium"
	confidenceLow        = "low"
	confidenceUnverified = "unverified"
)

// Location 表示一个数据源返回的原始地理位置信息（未经本地化）。
type Location struct {
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	Region      string `json:"province"`
	City        string `json:"city"`
}

// SourceDetails 保留两个数据源各自的查询结果，便于排查交叉验证差异。
type SourceDetails struct {
	IP2Location *Location `json:"ip2location,omitempty"`
	DBIP        *Location `json:"dbip,omitempty"`
}

// geoResult 是交叉验证后的完整结果。
type geoResult struct {
	Location      Location
	Sources       SourceDetails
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

// geoResolver 组合 IP2Location 与 DB-IP 两个数据源进行交叉验证。
// 两个 Reader 均为只读且可安全并发使用。
type geoResolver struct {
	ip2DB          *ip2x.DB
	mmdb           *maxminddb.Reader
	primary        string
	locale         string
	includeSources bool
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

	countryConflict := slices.Contains(res.Discrepancies, "country_code")
	picked, source := g.selectSource(ip2Raw, dbipRaw, countryConflict)
	if picked == nil {
		return res
	}
	res.Source = source
	res.Location = localizeLocation(*picked)

	if g.includeSources {
		if ip2Raw != nil {
			loc := localizeLocation(*ip2Raw)
			res.Sources.IP2Location = &loc
		}
		if dbipRaw != nil {
			loc := localizeLocation(*dbipRaw)
			res.Sources.DBIP = &loc
		}
	}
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
		Region:      localize("region_name", l.Region),
		City:        localize("city_name", l.City),
	}
}
