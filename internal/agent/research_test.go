package agent

import (
	"strings"
	"testing"
)

func TestAnnotateResearchSources(t *testing.T) {
	md := "结论：涨价[1](https://www.tomshardware.com/a) 与 [2](https://en.wikipedia.org/wiki/DDR4_SDRAM)。" +
		"官方口径[3](https://www.gov.cn/xx/a)。" +
		"同域转载不算独立来源[4](https://tomshardware.com/b)。" +
		"论坛说法[5](https://www.zhihu.com/q)。"
	got := AnnotateResearchSources(md)
	if len(got) != 4 {
		t.Fatalf("want 4 unique-domain sources, got %d: %+v", len(got), got)
	}
	byDomain := make(map[string]ResearchSource, len(got))
	for _, s := range got {
		byDomain[s.Domain] = s
		if !s.Independent {
			t.Fatalf("every listed source should be the first of its domain: %+v", s)
		}
	}
	if s, ok := byDomain["tomshardware.com"]; !ok || s.Tier != 3 {
		t.Fatalf("tomshardware: want tier 3, got %+v", s)
	}
	if s, ok := byDomain["en.wikipedia.org"]; !ok || s.Tier != 2 {
		t.Fatalf("en.wikipedia.org: want tier 2 via subdomain rule, got %+v", s)
	}
	if s, ok := byDomain["gov.cn"]; !ok || s.Tier != 1 {
		t.Fatalf("gov.cn: want tier 1 (suffix rule), got %+v", s)
	}
	if s, ok := byDomain["zhihu.com"]; !ok || s.Tier != 3 {
		t.Fatalf("zhihu: want tier 3, got %+v", s)
	}
}

func TestAnnotateResearchSourcesEmpty(t *testing.T) {
	if got := AnnotateResearchSources("no links here"); got != nil {
		t.Fatalf("want nil for link-free answer, got %+v", got)
	}
}

func TestBuildResearchTask(t *testing.T) {
	task := buildResearchTask([]ResearchAncestor{
		{Question: "为什么涨价？", Conclusion: strings.Repeat("长", 700)},
	}, "现在还值得买吗？")
	if !strings.Contains(task, "UNVERIFIED") || !strings.Contains(task, "现在还值得买吗？") {
		t.Fatalf("task missing premise header or question:\n%s", task)
	}
	if strings.Count(task, "长") > researchPremiseMaxRunes+2 { // + ellipsis rune allowance
		t.Fatalf("premise conclusion not truncated: %d runes", strings.Count(task, "长"))
	}
}
