package fanout

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const kmsSpec = SpecMarker + `
## Fan-out
` + "```yaml" + `
title: "Migrate {{.item.name}} to kmsv1beta1.KMSCryptoKeyRef"
labels: []
create: lazy
window: {start: 2, max: 8}
checkpoints: [2]
` + "```" + `

## Task
For ` + "`{{.item.name}}`" + `, switch its KMS reference.

## Items
- [ ] **ApigeeInstance** (` + "`apis/apigee/v1alpha1/instance_types.go`" + `)
- [x] **AlloyDBCluster** (already done)
- [ ] BigQueryDataset (` + "`apis/bigquery/v1beta1/bigquerydataset_types.go`" + `)
- [ ] Some thing - with a dash
not an item

## Finally
Remove ` + "`refs.KMSCryptoKeyRef`" + `.
`

func TestParse(t *testing.T) {
	spec, err := Parse(kmsSpec)
	if err != nil {
		t.Fatal(err)
	}
	want := Spec{
		Task: "For `{{.item.name}}`, switch its KMS reference.",
		Items: []Item{
			{Key: "apigeeinstance", Name: "ApigeeInstance", Line: "**ApigeeInstance** (`apis/apigee/v1alpha1/instance_types.go`)"},
			{Key: "bigquerydataset", Name: "BigQueryDataset", Line: "BigQueryDataset (`apis/bigquery/v1beta1/bigquerydataset_types.go`)"},
			{Key: "some-thing", Name: "Some thing", Line: "Some thing - with a dash"},
		},
		Finally: "Remove `refs.KMSCryptoKeyRef`.",
		Settings: Settings{
			Title:       "Migrate {{.item.name}} to kmsv1beta1.KMSCryptoKeyRef",
			Labels:      []string{},
			Create:      CreateLazy,
			Group:       Window{Start: 1, Max: 1},
			Window:      Window{Start: 2, Max: 8},
			Checkpoints: []int{2},
		},
	}
	for i, it := range want.Items {
		want.Items[i].Fields = map[string]any{"name": it.Name, "line": it.Line}
	}
	if diff := cmp.Diff(want, spec); diff != "" {
		t.Errorf("Parse() (-want +got):\n%s", diff)
	}
}

func TestParseDefaults(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want Settings
	}{
		{
			name: "no section",
			want: Settings{Title: defaultTitle, Create: CreateLazy, Group: Window{Start: 1, Max: 1}, Window: Window{Start: 2, Max: 8}, Checkpoints: []int{2}},
		},
		{
			name: "start only, checkpoint follows it",
			yaml: "window: {start: 3}",
			want: Settings{Title: defaultTitle, Create: CreateLazy, Group: Window{Start: 1, Max: 1}, Window: Window{Start: 3, Max: 8}, Checkpoints: []int{3}},
		},
		{
			name: "start above the default max",
			yaml: "window: {start: 10}",
			want: Settings{Title: defaultTitle, Create: CreateLazy, Group: Window{Start: 1, Max: 1}, Window: Window{Start: 10, Max: 10}, Checkpoints: []int{10}},
		},
		{
			name: "no checkpoints",
			yaml: "create: lazy\ncheckpoints: []",
			want: Settings{Title: defaultTitle, Create: CreateLazy, Group: Window{Start: 1, Max: 1}, Window: Window{Start: 2, Max: 8}, Checkpoints: []int{}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			md := "## Task\ndo {{.item.name}}\n\n## Items\n- [ ] a\n"
			if tc.yaml != "" {
				md += "\n## Fan-out\n```yaml\n" + tc.yaml + "\n```\n"
			}
			spec, err := Parse(md)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, spec.Settings); diff != "" {
				t.Errorf("settings (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name, md, want string
	}{
		{"no task", "## Items\n- [ ] a\n", "Task"},
		{"no items section", "## Task\nx\n", "Items"},
		{"no checklist", "## Task\nx\n## Items\n- a\n", "checklist"},
		{"duplicate key", "## Task\nx\n## Items\n- [ ] Foo Bar\n- [ ] foo-bar\n", "same key"},
		{"bad create", "## Task\nx\n## Items\n- [ ] a\n## Fan-out\ncreate: some\n", "create"},
		{"bad window", "## Task\nx\n## Items\n- [ ] a\n## Fan-out\nwindow: {start: 4, max: 2}\n", "window"},
		{"unknown setting", "## Task\nx\n## Items\n- [ ] a\n## Fan-out\nwindows: 2\n", "windows"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.md)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Parse() error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestHeadingsInFencesAreText(t *testing.T) {
	md := "## Task\nRun:\n```sh\n## Items\n```\n\n## Items\n- [ ] a\n"
	spec, err := Parse(md)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(spec.Task, "## Items") || len(spec.Items) != 1 {
		t.Errorf("got task %q, items %v", spec.Task, spec.Items)
	}
	if HasSpecHeadings("## Task\n```\n## Items\n```\n") {
		t.Error("HasSpecHeadings() saw a heading inside a fence")
	}
}

func TestChildBodyMarker(t *testing.T) {
	spec, err := Parse(kmsSpec)
	if err != nil {
		t.Fatal(err)
	}
	body := spec.ChildBody(13781, "KMS refs", spec.Items[:1])
	if !strings.HasPrefix(body, "For `ApigeeInstance`, switch") {
		t.Errorf("body does not start with the task for the item:\n%s", body)
	}
	parent, key, final, ok := ParseMarker(body)
	if !ok || parent != 13781 || !slices.Equal(key, []string{"apigeeinstance"}) || final {
		t.Errorf("ParseMarker() = %d %q %v %v", parent, key, final, ok)
	}
	parent, key, final, ok = ParseMarker(spec.FinalBody(13781))
	if !ok || parent != 13781 || key != nil || !final {
		t.Errorf("ParseMarker(final) = %d %q %v %v", parent, key, final, ok)
	}
	if got := spec.ChildTitle(13781, "KMS refs", spec.Items[:1]); got != "Migrate ApigeeInstance to kmsv1beta1.KMSCryptoKeyRef" {
		t.Errorf("ChildTitle() = %q", got)
	}
}

func TestStateRoundTrip(t *testing.T) {
	st := State{Window: 3, Group: 1, Counted: []int{1201}, Checkpoints: []int{2}, Children: map[string]int{"a": 1201}, Started: []int{1201}}
	in := Input{Spec: Spec{Items: []Item{{Key: "a", Name: "a"}}, Settings: Settings{Window: Window{Start: 2, Max: 8}}}}
	got, ok := ParseState(Progress(in, st, nil))
	if !ok {
		t.Fatal("ParseState() found no state")
	}
	if diff := cmp.Diff(st, *got); diff != "" {
		t.Errorf("state (-want +got):\n%s", diff)
	}
}

// tfFieldSpec is the handoff's example: structured items, two for one Kind,
// named by an id.
const tfFieldSpec = "## Fan-out\n```yaml\n" +
	"title: \"[tf-field] {{.item.kind}}: add {{.item.fields}}\"\n" +
	"labels: [enhancement, workflow/tf-field, overseer/triage]\n" +
	"window: {start: 2, max: 6}\n" +
	"checkpoints: [2]\n" +
	"items:\n  name: \"{{.id}}\"\n" +
	"```\n\n" +
	"## Task\nAdd `{{.item.fields}}` to `{{.item.kind}}`.\n\n" +
	"```factory-graph\ngraph: kcc-tf-field\ngrouped: true\nparams:\n  kind: {{.item.kind}}\n  fields: \"{{.item.fields}}\"\n```\n\n" +
	"## Items\n```yaml\n" +
	"- id: alloydbcluster-subscriptiontype\n  kind: AlloyDBCluster\n  fields: subscriptionType\n" +
	"- id: sqlinstance-iops\n  kind: SQLInstance\n  fields: settings.dataDiskProvisionedIops, settings.dataDiskProvisionedThroughput\n  notes: [one, two]\n" +
	"- id: sqlinstance-connectionpool\n  kind: SQLInstance\n  fields: settings.connectionPoolConfig\n" +
	"```\n"

func TestParseInlineYAMLItems(t *testing.T) {
	spec, err := Parse(tfFieldSpec)
	if err != nil {
		t.Fatal(err)
	}
	if spec.NeedsLoadItems() {
		t.Error("NeedsLoadItems() = true for inline items")
	}
	var keys []string
	for _, it := range spec.Items {
		keys = append(keys, it.Key)
	}
	if want := []string{"alloydbcluster-subscriptiontype", "sqlinstance-iops", "sqlinstance-connectionpool"}; !slices.Equal(keys, want) {
		t.Fatalf("keys %q, want %q", keys, want)
	}
	iops := spec.Items[1]
	wantFields := map[string]any{
		"id": "sqlinstance-iops", "name": "sqlinstance-iops", "kind": "SQLInstance",
		"fields": "settings.dataDiskProvisionedIops, settings.dataDiskProvisionedThroughput",
		"notes":  []any{"one", "two"},
	}
	if diff := cmp.Diff(wantFields, iops.Fields); diff != "" {
		t.Errorf("fields (-want +got):\n%s", diff)
	}
	if iops.Name != "sqlinstance-iops" || iops.Line != "sqlinstance-iops" {
		t.Errorf("name %q, line %q", iops.Name, iops.Line)
	}
	if got := spec.ChildTitle(7, "P", spec.Items[1:2]); got != "[tf-field] SQLInstance: add settings.dataDiskProvisionedIops, settings.dataDiskProvisionedThroughput" {
		t.Errorf("ChildTitle() = %q", got)
	}
	body := spec.ChildBody(7, "P", spec.Items[2:3])
	for _, want := range []string{"kind: SQLInstance\n", "fields: \"settings.connectionPoolConfig\"\n", "### Items\n- sqlinstance-connectionpool\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("ChildBody() lacks %q:\n%s", want, body)
		}
	}
	if _, keys, _, _ := ParseMarker(body); !slices.Equal(keys, []string{"sqlinstance-connectionpool"}) {
		t.Errorf("marker keys %q", keys)
	}
}

func TestParseInlineYAMLItemsDefaults(t *testing.T) {
	tests := []struct {
		name, md string
		want     []string
	}{
		{
			name: "named by name, no items block",
			md:   "## Task\nDo {{.item.name}} ({{.item.kind}}).\n## Items\n```yaml\n- {name: a, kind: A}\n- {name: b, kind: B}\n```\n",
			want: []string{"a", "b"},
		},
		{
			name: "strings, yml fence, prose around it",
			md:   "## Task\nDo {{.item.name}}.\n## Items\nThe kinds:\n\n```yml\n- Foo\n- Bar\n```\n\nThat is all.\n",
			want: []string{"Foo", "Bar"},
		},
		{
			name: "where and name without from",
			md:   "## Fan-out\n```yaml\nitems:\n  name: \"{{.kind}}\"\n  where: '{{not .done}}'\n```\n## Task\nDo {{.item.kind}}.\n## Items\n```yaml\n- {kind: A, done: false}\n- {kind: B, done: true}\n- {kind: C, done: false}\n```\n",
			want: []string{"A", "C"},
		},
		{
			name: "a checklist with a non-yaml fence stays a checklist",
			md:   "## Task\nDo {{.item.name}}.\n## Items\n```text\nnotes\n```\n- [ ] a\n- [x] b\n",
			want: []string{"a"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := Parse(tc.md)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, it := range spec.Items {
				got = append(got, it.Name)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("items (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParseInlineYAMLItemsErrors(t *testing.T) {
	const task = "## Task\nx\n"
	yamlItems := func(body string) string { return "## Items\n```yaml\n" + body + "```\n" }
	tests := []struct{ name, md, want string }{
		{"duplicate keys", task + yamlItems("- Foo Bar\n- foo-bar\n"), "same key"},
		{"invalid yaml", task + yamlItems("- {a: [\n"), "## Items: yaml"},
		{"a map, not a sequence", task + yamlItems("a: 1\n"), "not a sequence"},
		{"a scalar, not a sequence", task + yamlItems("just text\n"), "not a sequence"},
		{"an empty sequence", task + yamlItems("[]\n"), "sequence is empty"},
		{"an empty block", task + yamlItems(""), "block is empty"},
		{"an element neither object nor string", task + yamlItems("- 3\n"), "element 0 is neither"},
		{"no name and no items.name", task + yamlItems("- {kind: A}\n"), "items.name, for element 0"},
		{"both items.from and inline items", fmtSpec("", "x") + yamlItems("- a\n"), "both"},
		{"items without from on a checklist", "## Fan-out\nitems: {name: \"{{.kind}}\"}\n" + task + "## Items\n- [ ] a\n", "no from"},
		{"items without from and no ## Items", "## Fan-out\nitems: {name: \"{{.kind}}\"}\n" + task, "no from"},
		{"select without from", "## Fan-out\nitems: {select: .a}\n" + task + yamlItems("- a\n"), "items.select needs one"},
		{"checklist and yaml mixed", task + "## Items\n- [ ] a\n```yaml\n- b\n```\n", "both checklist lines and a fenced yaml block"},
		{"two yaml blocks", task + "## Items\n```yaml\n- a\n```\n```yaml\n- b\n```\n", "2 fenced yaml blocks"},
		{"a template field an item lacks", "## Task\nDo {{.item.kind}}.\n" + yamlItems("- {name: a, kind: A}\n- {name: b}\n"), "for item \"b\""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.md)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Parse() error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}
