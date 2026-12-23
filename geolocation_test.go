package main

import (
	"net/netip"
	"os"
	"reflect"
	"testing"

	"github.com/oschwald/maxminddb-golang"
	"github.com/pg9182/ip2x"
)

func TestCrossValidate(t *testing.T) {
	base := &Location{CountryCode: "CN", Country: "China", Region: "Beijing", City: "Beijing"}
	tests := []struct {
		name        string
		ip2         *Location
		dbip        *Location
		wantConf    string
		wantDiscrep []string
	}{
		{
			name:     "完全一致",
			ip2:      base,
			dbip:     &Location{CountryCode: "cn", Region: " beijing ", City: "BEIJING"},
			wantConf: confidenceHigh,
		},
		{
			name:        "国家一致但城市不同",
			ip2:         base,
			dbip:        &Location{CountryCode: "CN", Region: "Beijing", City: "Jinrongjie"},
			wantConf:    confidenceMedium,
			wantDiscrep: []string{"city"},
		},
		{
			name:        "国家不一致",
			ip2:         base,
			dbip:        &Location{CountryCode: "SG", Region: "", City: "Singapore"},
			wantConf:    confidenceLow,
			wantDiscrep: []string{"country_code", "province", "city"},
		},
		{
			name:     "仅单数据源",
			ip2:      base,
			dbip:     nil,
			wantConf: confidenceUnverified,
		},
		{
			name:     "两个数据源均无结果",
			ip2:      nil,
			dbip:     nil,
			wantConf: confidenceUnverified,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf, discrepancies := crossValidate(tt.ip2, tt.dbip)
			if conf != tt.wantConf {
				t.Errorf("confidence = %q, want %q", conf, tt.wantConf)
			}
			if !reflect.DeepEqual(discrepancies, tt.wantDiscrep) {
				t.Errorf("discrepancies = %v, want %v", discrepancies, tt.wantDiscrep)
			}
		})
	}
}

func TestSelectSource(t *testing.T) {
	ip2 := &Location{CountryCode: "CN", City: "Nanjing"}
	dbip := &Location{CountryCode: "CN", City: "Jinan"}

	tests := []struct {
		name            string
		primary         string
		ip2             *Location
		dbip            *Location
		countryConflict bool
		wantSource      string
		wantLocation    *Location
	}{
		{"默认优先DB-IP", sourceDBIP, ip2, dbip, false, sourceDBIP, dbip},
		{"优先IP2Location", sourceIP2Location, ip2, dbip, false, sourceIP2Location, ip2},
		{"国家冲突强制IP2Location", sourceDBIP, ip2, dbip, true, sourceIP2Location, ip2},
		{"国家冲突且主源为IP2Location", sourceIP2Location, ip2, dbip, true, sourceIP2Location, ip2},
		{"主源缺失回退DB-IP", sourceIP2Location, nil, dbip, false, sourceDBIP, dbip},
		{"主源缺失回退IP2Location", sourceDBIP, ip2, nil, false, sourceIP2Location, ip2},
		{"均无结果", sourceDBIP, nil, nil, false, "", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &geoResolver{primary: tt.primary}
			got, source := g.selectSource(tt.ip2, tt.dbip, tt.countryConflict)
			if got != tt.wantLocation || source != tt.wantSource {
				t.Errorf("selectSource() = (%v, %q), want (%v, %q)", got, source, tt.wantLocation, tt.wantSource)
			}
		})
	}
}

func TestLocalizeLocation(t *testing.T) {
	orig := localization
	t.Cleanup(func() { localization = orig })
	localization.Countries = map[string]string{"CN": "中国"}
	localization.Regions = map[string]string{"Shandong": "山东省"}
	localization.Cities = map[string]string{"Jinan": "济南"}

	got := localizeLocation(Location{
		CountryCode: "CN",
		Country:     "中国",
		Region:      "Shandong",
		City:        "Jinan",
	})
	want := Location{Country: "中国", CountryCode: "CN", Region: "山东省", City: "济南"}
	if got != want {
		t.Errorf("localizeLocation() = %+v, want %+v", got, want)
	}

	// 本地化文件缺失国家码时回退到 DB-IP 自带名称
	got = localizeLocation(Location{CountryCode: "ZZ", Country: "测试国"})
	if got.Country != "测试国" {
		t.Errorf("country fallback = %q, want 测试国", got.Country)
	}
}

func TestQueryIPWithRealDatabases(t *testing.T) {
	const (
		binPath  = "./IP2LOCATION-LITE-DB11.BIN"
		mmdbPath = "./dbip-city-lite.mmdb"
	)
	if _, err := os.Stat(binPath); err != nil {
		t.Skipf("跳过集成测试: 缺少 %s", binPath)
	}
	if _, err := os.Stat(mmdbPath); err != nil {
		t.Skipf("跳过集成测试: 缺少 %s", mmdbPath)
	}

	f, err := os.Open(binPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ip2DB, err := ip2x.New(f)
	if err != nil {
		t.Fatal(err)
	}
	mm, err := maxminddb.Open(mmdbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer mm.Close()

	origResolver := resolver
	t.Cleanup(func() { resolver = origResolver })
	resolver = &geoResolver{
		ip2DB:          ip2DB,
		mmdb:           mm,
		primary:        sourceDBIP,
		locale:         "zh-CN",
		includeSources: true,
	}
	loadMap("zh-CN")

	tests := []struct {
		ip           string
		wantConf     string
		wantSource   string
		wantVerified bool
		wantCountry  string
		wantErr      bool
	}{
		{"8.8.8.8", confidenceHigh, sourceDBIP, true, "美国", false},
		{"114.114.114.114", confidenceMedium, sourceDBIP, false, "中国", false},
		{"119.29.29.29", confidenceLow, sourceIP2Location, false, "中国", false},
		{"2001:4860:4860::8888", confidenceUnverified, sourceDBIP, false, "加拿大", false},
		{"102.199.8.164", confidenceUnverified, sourceDBIP, false, "毛里求斯", false}, // IP2Location 全 "-" 占位，应回退 DB-IP
		{"not-an-ip", "", "", false, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.ip, func(t *testing.T) {
			got := queryIP(tt.ip)
			if tt.wantErr {
				if got.Error == "" {
					t.Fatalf("期望返回错误，实际: %+v", got)
				}
				return
			}
			if got.Error != "" {
				t.Fatalf("查询失败: %s", got.Error)
			}
			if got.Confidence != tt.wantConf || got.Source != tt.wantSource || got.Verified != tt.wantVerified || got.Country != tt.wantCountry {
				t.Errorf("queryIP(%s) = %+v", tt.ip, got)
			}
		})
	}

	// IPv4-only 的 IP2Location 库不应对 IPv6 返回脏数据
	loc, err := resolver.lookupIP2Location(netip.MustParseAddr("2001:4860:4860::8888"))
	if err != nil || loc != nil {
		t.Errorf("IPv6 应跳过 IP2Location: loc=%v err=%v", loc, err)
	}

	// 国家冲突时无论 -primary 如何设置，均采用 IP2Location
	conflict := queryIP("119.29.29.29")
	if conflict.Confidence != confidenceLow || conflict.Source != sourceIP2Location || conflict.CountryCode != "CN" {
		t.Errorf("国家冲突应强制使用 IP2Location: %+v", conflict)
	}
	resolver.primary = sourceIP2Location
	conflict = queryIP("119.29.29.29")
	if conflict.Source != sourceIP2Location || conflict.CountryCode != "CN" {
		t.Errorf("-primary=ip2location 时国家冲突应使用 IP2Location: %+v", conflict)
	}
	agree := queryIP("8.8.8.8")
	if agree.Confidence != confidenceHigh || agree.Source != sourceIP2Location {
		t.Errorf("国家一致时应遵循主源 ip2location: %+v", agree)
	}
}
