package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
)

func TestFiltersBuild(t *testing.T) {
	if e, err := (Filters{}).Build(); e != nil || err != nil {
		t.Errorf("no filter: %v, %v; want nil", e, err)
	}
	e, err := Filters{LinkedAccounts: []string{"123456789012"}}.Build()
	if err != nil || e.Dimensions == nil || e.And != nil {
		t.Errorf("one condition: %+v, %v; want it alone, not in And", e, err)
	}
	fe, _ := parseExpression([]byte(`{"Or":[{"Tags":{"Key":"team","Values":["a"]}},{"CostCategories":{"Key":"Env","Values":["prod"]}}]}`))
	e, err = Filters{
		LinkedAccounts: []string{"123456789012", "210987654321"},
		Tags:           []string{"app=my", "team = web, api"},
		Regions:        []string{"us-east-1", "global"},
		CostCategories: []string{"Env=prod"},
		Services:       []string{"Amazon Simple Storage Service"},
		Expression:     fe,
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	eq := []cetypes.MatchOption{cetypes.MatchOptionEquals}
	want := &cetypes.Expression{And: []cetypes.Expression{
		{Dimensions: &cetypes.DimensionValues{Key: cetypes.DimensionLinkedAccount, Values: []string{"123456789012", "210987654321"}}},
		{Dimensions: &cetypes.DimensionValues{Key: cetypes.DimensionRegion, Values: []string{"us-east-1", "global"}}},
		{Dimensions: &cetypes.DimensionValues{Key: cetypes.DimensionService, Values: []string{"Amazon Simple Storage Service"}}},
		{Tags: &cetypes.TagValues{Key: aws.String("app"), Values: []string{"my"}, MatchOptions: eq}},
		{Tags: &cetypes.TagValues{Key: aws.String("team"), Values: []string{"web", "api"}, MatchOptions: eq}},
		{CostCategories: &cetypes.CostCategoryValues{Key: aws.String("Env"), Values: []string{"prod"}, MatchOptions: eq}},
		*fe,
	}}
	if !reflect.DeepEqual(e, want) {
		got, _ := json.Marshal(e)
		t.Errorf("filter %s", got)
	}
}

func TestFiltersBuildRefuses(t *testing.T) {
	for name, f := range map[string]Filters{
		"short account":         {LinkedAccounts: []string{"12345"}},
		"account twice":         {LinkedAccounts: []string{"123456789012", "123456789012"}},
		"tag without value":     {Tags: []string{"app="}},
		"tag without key":       {Tags: []string{"=my"}},
		"tag without =":         {Tags: []string{"app"}},
		"cost category bad key": {CostCategories: []string{"Env!=prod"}},
		"long cost category":    {CostCategories: []string{strings.Repeat("a", 51) + "=x"}},
		"region twice":          {Regions: []string{"us-east-1", "us-east-1"}},
	} {
		if _, err := f.Build(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseExpression(t *testing.T) {
	good := []string{
		`{"Dimensions":{"Key":"LINKED_ACCOUNT","Values":["123456789012"]}}`,
		`{"Dimensions":{"Key":"SERVICE","Values":["AWS Lambda"],"MatchOptions":["EQUALS","CASE_SENSITIVE"]}}`,
		`{"Not":{"Dimensions":{"Key":"RECORD_TYPE","Values":["Credit","Refund"]}}}`,
		`{"Tags":{"MatchOptions":["ABSENT"]}}`,
		`{"Tags":{"Key":"app","MatchOptions":["ABSENT"]}}`,
		`{"CostCategories":{"Key":"Team","Values":["web"]}}`,
		`{"ProductAttributes":{"Key":"model","Values":["Claude Sonnet 5"]}}`,
		`{"And":[{"Dimensions":{"Key":"SERVICE","Values":["AWS Lambda"]}},{"Not":{"Tags":{"Key":"env","Values":["dev"]}}}]}`,
		`{"Or":[{"And":[{"Dimensions":{"Key":"SERVICE","Values":["A"]}},{"Tags":{"Key":"k","Values":["v"]}}]},{"Dimensions":{"Key":"SERVICE","Values":["B"]}}]}`,
	}
	for _, s := range good {
		if _, err := parseExpression([]byte(s)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	bad := map[string]string{
		"unknown key":              `{"Dimension":{"Key":"SERVICE","Values":["x"]}}`,
		"unknown nested key":       `{"Tags":{"Key":"app","Value":["x"]}}`,
		"two roots":                `{"And":[{"Tags":{"Key":"a","Values":["b"]}}],"Dimensions":{"Key":"REGION","Values":["x"]}}`,
		"no root":                  `{}`,
		"two values":               `{"Tags":{"Key":"a","Values":["b"]}} {}`,
		"not JSON":                 `Tags: a`,
		"empty And":                `{"And":[]}`,
		"SERVICE in Not":           `{"Not":{"Dimensions":{"Key":"SERVICE","Values":["AWS Lambda"]}}}`,
		"SERVICE deep in Not":      `{"Not":{"And":[{"Dimensions":{"Key":"SERVICE","Values":["A"]}},{"Tags":{"Key":"k","Values":["v"]}}]}}`,
		"SERVICE in part of an Or": `{"Or":[{"Dimensions":{"Key":"SERVICE","Values":["A"]}},{"Tags":{"Key":"k","Values":["v"]}}]}`,
		"unknown dimension":        `{"Dimensions":{"Key":"COLOR","Values":["red"]}}`,
		"dimension of rules only":  `{"Dimensions":{"Key":"LINKED_ACCOUNT_NAME","Values":["prod"]}}`,
		"dimension STARTS_WITH":    `{"Dimensions":{"Key":"REGION","Values":["us"],"MatchOptions":["STARTS_WITH"]}}`,
		"dimension without values": `{"Dimensions":{"Key":"REGION"}}`,
		"ABSENT with values":       `{"Tags":{"Key":"app","Values":["x"],"MatchOptions":["ABSENT"]}}`,
		"tag key without values":   `{"Tags":{"Key":"app"}}`,
		"tag CONTAINS":             `{"Tags":{"Key":"app","Values":["x"],"MatchOptions":["CONTAINS"]}}`,
		"product attribute no key": `{"ProductAttributes":{"Values":["x"]}}`,
		"case sensitive alone":     `{"ProductAttributes":{"Key":"model","Values":["x"],"MatchOptions":["CASE_SENSITIVE"]}}`,
		"long value":               `{"Tags":{"Key":"app","Values":["` + strings.Repeat("x", 1025) + `"]}}`,
		"too deep":                 strings.Repeat(`{"Not":`, 40) + `{"Tags":{"Key":"a","Values":["b"]}}` + strings.Repeat(`}`, 40),
	}
	for name, s := range bad {
		if _, err := parseExpression([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadExpression(t *testing.T) {
	path := filepath.Join(t.TempDir(), "filter.json")
	os.WriteFile(path, []byte(`{"Tags":{"Key":"app","Values":["my"]}}`+"\n"), 0o600)
	e, err := LoadExpression(path)
	if err != nil || e.Tags == nil || *e.Tags.Key != "app" {
		t.Errorf("LoadExpression: %+v, %v", e, err)
	}
	if _, err := LoadExpression(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("a missing file is accepted")
	}
}

func TestExclusions(t *testing.T) {
	e := Exclusions{Services: []string{"Tax"}, RecordTypes: []string{"Credit"}}
	for _, c := range []struct {
		service, recordType string
		want                bool
	}{
		{"Tax", "Tax", true}, {"tax", "Tax", false}, {"AWS Lambda", "credit", true}, {"AWS Lambda", "Usage", false},
	} {
		if got := e.excludes(c.service, c.recordType); got != c.want {
			t.Errorf("excludes(%q, %q) = %v, want %v", c.service, c.recordType, got, c.want)
		}
	}
}
