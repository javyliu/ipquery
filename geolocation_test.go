package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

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
	localization.Regions = map[string]string{"Shandong": "山东省", "Guangdong": "广东省"}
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

	got = localizeLocation(Location{CountryCode: "ZZ", Country: "测试国"})
	if got.Country != "测试国" {
		t.Errorf("country fallback = %q, want 测试国", got.Country)
	}

	got = localizeLocation(Location{CountryCode: "CN", Region: "Guangdong Sheng"})
	if got.Region != "广东省" {
		t.Errorf("省份后缀兜底 = %q, want 广东省", got.Region)
	}
}

func TestLocalizeCurlyQuotes(t *testing.T) {
	orig := localization
	t.Cleanup(func() { localization = orig })
	localization.Countries = map[string]string{"CN": "中国"}
	localization.Regions = map[string]string{"Shandong": "山东省"}
	localization.Cities = map[string]string{"Tai'an": "泰安", "O'Brien": "奥布莱恩"}

	tests := []struct {
		field string
		value string
		want  string
	}{
		{"city_name", "Tai’an", "泰安"},
		{"city_name", "Tai‘an", "泰安"},
		{"city_name", "Taiʼan", "泰安"},
		{"city_name", "Tai′an", "泰安"},
		{"city_name", "Tai'an", "泰安"},
		{"city_name", "O’Brien", "奥布莱恩"},
		{"city_name", "Unknown’City", "Unknown’City"},
		{"region_name", "Shandong", "山东省"},
	}
	for _, tt := range tests {
		if got := localize(tt.field, tt.value); got != tt.want {
			t.Errorf("localize(%q, %q) = %q, want %q", tt.field, tt.value, got, tt.want)
		}
	}

	got := localizeLocation(Location{CountryCode: "CN", Region: "Shandong Sheng", City: "Tai’an"})
	want := Location{Country: "中国", CountryCode: "CN", Region: "山东省", City: "泰安"}
	if got != want {
		t.Errorf("localizeLocation() = %+v, want %+v", got, want)
	}
}

func TestLoadMapByFilename(t *testing.T) {
	orig := localization
	t.Cleanup(func() { localization = orig })

	path := filepath.Join(t.TempDir(), "custom-zh.json")
	content := `{"countries":{"CN":"中国"},"regions":{"Shandong":"山东省"},"cities":{"Tai'an":"泰安"}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	loadMap(path)
	if got := localize("city_name", "Tai’an"); got != "泰安" {
		t.Errorf("本地化文件按路径加载失败: got=%q", got)
	}
	if got := mmdbLocaleFromPath(path); got != "custom-zh" {
		t.Errorf("MMDB 语言标签 = %q, want custom-zh", got)
	}
}

func TestMMDBLocaleFromPath(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{defaultLocalePath, "zh-CN"},
		{"./zh-CN.json", "zh-CN"},
		{"zh-CN.json", "zh-CN"},
		{"/etc/ipquery/en-US.json", "en-US"},
		{"zh-CN", "zh-CN"},
	}
	for _, tt := range tests {
		if got := mmdbLocaleFromPath(tt.path); got != tt.want {
			t.Errorf("mmdbLocaleFromPath(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestVerificationCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "cache.db")
	c := loadVerificationCache(path)
	t.Cleanup(func() { _ = c.close() })
	if _, ok := c.get("8.8.8.8"); ok {
		t.Fatal("新缓存不应包含数据")
	}

	res := geoResult{
		Location:      Location{Country: "中国", CountryCode: "CN", Region: "广东省", City: "广州"},
		Confidence:    confidenceLow,
		Discrepancies: []string{"country_code", "province"},
	}
	c.set("119.29.29.29", res)

	reloaded := loadVerificationCache(path)
	t.Cleanup(func() { _ = reloaded.close() })
	got, ok := reloaded.get("119.29.29.29")
	if !ok || got.Location != res.Location || got.Confidence != confidenceLow ||
		got.Verified != res.Verified || !reflect.DeepEqual(got.Discrepancies, res.Discrepancies) {
		t.Fatalf("重新加载缓存失败: got=%+v ok=%v", got, ok)
	}
	if got.VerifiedAt == "" {
		t.Error("缓存条目缺少 verified_at")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("SQLite 缓存文件未生成: %v", err)
	}

	// 同一 IP 再次写入应为增量更新而非重复插入
	res.Location.City = "深圳"
	c.set("119.29.29.29", res)
	reloaded2 := loadVerificationCache(path)
	t.Cleanup(func() { _ = reloaded2.close() })
	got2, _ := reloaded2.get("119.29.29.29")
	if got2.City != "深圳" {
		t.Errorf("增量更新后城市 = %q, want 深圳", got2.City)
	}
}

func TestCacheFirstShortCircuit(t *testing.T) {
	// 不配置任何本地数据库，只预置一条缓存：命中后必须直接返回，不触达核验器
	c := loadVerificationCache("")
	c.set("119.29.29.29", geoResult{
		Location:      Location{Country: "中国", CountryCode: "CN", Region: "广东省", City: "广州"},
		Confidence:    confidenceLow,
		Discrepancies: []string{"country_code", "province", "city"},
	})
	stub := &stubVerifier{err: errors.New("缓存命中时不应调用在线核验")}
	g := &geoResolver{cache: c, verifier: stub}
	got := g.resolve(netip.MustParseAddr("119.29.29.29"))
	if got.Source != sourceCache || got.Confidence != confidenceLow || got.Location.City != "广州" ||
		!reflect.DeepEqual(got.Discrepancies, []string{"country_code", "province", "city"}) {
		t.Errorf("缓存优先短路失败: %+v", got)
	}
	if stub.calls != 0 {
		t.Errorf("缓存命中不应调用在线核验，实际调用 %d 次", stub.calls)
	}
}

func TestWhoisVerifier(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/8.8.8.8":
			// 带 fields 参数时 ipwho.is 不返回 success 字段
			_, _ = w.Write([]byte(`{"country_code":"US","region":"California","city":"Mountain View"}`))
		case "/1.1.1.1":
			_, _ = w.Write([]byte(`{"success":false,"message":"Invalid IP address."}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	v := &whoisVerifier{baseURL: srv.URL, client: &http.Client{Timeout: time.Second}}
	loc, err := v.Lookup(netip.MustParseAddr("8.8.8.8"))
	if err != nil {
		t.Fatal(err)
	}
	want := Location{CountryCode: "US", Region: "California", City: "Mountain View"}
	if *loc != want {
		t.Errorf("Lookup() = %+v, want %+v", *loc, want)
	}
	if _, err := v.Lookup(netip.MustParseAddr("1.1.1.1")); err == nil {
		t.Error("期望 success=false 返回错误")
	}
	if _, err := v.Lookup(netip.MustParseAddr("9.9.9.9")); err == nil {
		t.Error("期望 404 返回错误")
	}
}

func TestWhoisVerifierTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte(`{"country_code":"CN","region":"Guangdong","city":"Guangzhou"}`))
	}))
	defer srv.Close()

	v := &whoisVerifier{baseURL: srv.URL, client: &http.Client{Timeout: 50 * time.Millisecond}}
	if _, err := v.Lookup(netip.MustParseAddr("119.29.29.29")); err == nil {
		t.Fatal("超时后应返回错误")
	}
}

type stubVerifier struct {
	calls int
	loc   *Location
	err   error
}

func (s *stubVerifier) Lookup(netip.Addr) (*Location, error) {
	s.calls++
	return s.loc, s.err
}

func TestQueryIPWithRealDatabases(t *testing.T) {
	binPath := defaultDBPath
	mmdbPath := defaultMMDBPath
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
	loadMap(defaultLocalePath)

	resolver = &geoResolver{
		ip2DB:   ip2DB,
		mmdb:    mm,
		primary: sourceDBIP,
		locale:  mmdbLocaleFromPath(defaultLocalePath),
		cache:   loadVerificationCache(""),
	}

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
		{"102.199.8.164", confidenceUnverified, sourceDBIP, false, "毛里求斯", false},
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

	// 在线核验：国家冲突（119.29.29.29）与省份不一致（114.114.114.114）触发，
	// 仅城市不一致（202.106.0.20）不触发；结果写缓存，下次直接采用并标记 cache
	cachePath := filepath.Join(t.TempDir(), "whois.db")
	stub := &stubVerifier{loc: &Location{CountryCode: "CN", Region: "Guangdong", City: "Guangzhou"}}
	cache := loadVerificationCache(cachePath)
	t.Cleanup(func() { _ = cache.close() })
	resolver = &geoResolver{
		ip2DB:    ip2DB,
		mmdb:     mm,
		primary:  sourceDBIP,
		locale:   mmdbLocaleFromPath(defaultLocalePath),
		verifier: stub,
		cache:    cache,
	}

	first := queryIP("119.29.29.29")
	if first.Source != sourceIPWho || first.CountryCode != "CN" || first.City != "广州" {
		t.Errorf("首次核验应标记 whois: %+v", first)
	}
	second := queryIP("119.29.29.29")
	if second.Source != sourceCache || second.City != "广州" || stub.calls != 1 {
		t.Errorf("再次查询应命中缓存 cache 且不再请求远程: %+v calls=%d", second, stub.calls)
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Errorf("核验缓存文件未生成: %v", err)
	}

	provinceDiff := queryIP("114.114.114.114")
	if provinceDiff.Source != sourceIPWho || stub.calls != 2 {
		t.Errorf("省份不一致应触发在线核验: %+v calls=%d", provinceDiff, stub.calls)
	}
	cityOnlyDiff := queryIP("202.106.0.20")
	if cityOnlyDiff.Source != sourceDBIP || stub.calls != 2 {
		t.Errorf("仅城市不一致不应触发在线核验: %+v calls=%d", cityOnlyDiff, stub.calls)
	}

	// 在线核验报错时优先使用 primary 结果，source 标记为实际来源
	fallbackCache := loadVerificationCache("")
	resolver = &geoResolver{
		ip2DB:    ip2DB,
		mmdb:     mm,
		primary:  sourceDBIP,
		locale:   mmdbLocaleFromPath(defaultLocalePath),
		verifier: &stubVerifier{err: os.ErrDeadlineExceeded},
		cache:    fallbackCache,
	}
	fallback := queryIP("119.29.29.29")
	if fallback.Source != sourceDBIP || fallback.CountryCode != "SG" || fallback.Confidence != confidenceLow {
		t.Errorf("核验报错时应使用 primary=dbip: %+v", fallback)
	}
	resolver.primary = sourceIP2Location
	fallback = queryIP("119.29.29.29")
	if fallback.Source != sourceIP2Location || fallback.CountryCode != "CN" {
		t.Errorf("核验报错时应使用 primary=ip2location: %+v", fallback)
	}
	// 主源缺失时回退另一数据源
	resolver.mmdb = nil
	fallback = queryIP("119.29.29.29")
	if fallback.Source != sourceIP2Location || fallback.CountryCode != "CN" {
		t.Errorf("primary=ip2location 且主源缺失时应回退另一源: %+v", fallback)
	}
	resolver.primary = sourceDBIP
	fallback = queryIP("119.29.29.29")
	if fallback.Source != sourceIP2Location || fallback.CountryCode != "CN" {
		t.Errorf("primary=dbip 且主源缺失时应回退另一源: %+v", fallback)
	}
}
