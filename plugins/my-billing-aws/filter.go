package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
)

// Filters are the conditions of the costs to import: the structured ones, and an Expression of Cost Explorer, all
// ANDed into the request's Filter.
type Filters struct {
	LinkedAccounts []string
	// Tags are key=value[,value...], each a condition; the values of one are ORed.
	Tags           []string
	Regions        []string
	CostCategories []string
	Services       []string
	// Expression is the content of -filter-file, if any.
	Expression *cetypes.Expression
}

// Exclusions are the groups left out of the lines, as Cost Explorer refuses a SERVICE filter inside Not.
type Exclusions struct {
	Services    []string
	RecordTypes []string
}

// excludes reports whether the group of service and record type is left out. Services are matched exactly, as Cost
// Explorer names them; record types without regard to case.
func (e Exclusions) excludes(service, recordType string) bool {
	if slices.Contains(e.Services, service) {
		return true
	}
	return slices.ContainsFunc(e.RecordTypes, func(r string) bool { return strings.EqualFold(r, recordType) })
}

// splitList splits comma-separated values, dropping the blanks.
func splitList(v string) []string {
	var out []string
	for s := range strings.SplitSeq(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

var accountIDRe = regexp.MustCompile(`^[0-9]{12}$`)

// maxValue is the longest value of a DimensionValues, TagValues, or CostCategoryValues of the API reference.
const maxValue = 1024

// Build returns the Filter of GetCostAndUsage, or nil when there is no condition: one condition alone, or
// several in And.
func (f Filters) Build() (*cetypes.Expression, error) {
	var all []cetypes.Expression
	dim := func(flag string, key cetypes.Dimension, values []string) error {
		if len(values) == 0 {
			return nil
		}
		for i, v := range values {
			if len(v) > maxValue {
				return fmt.Errorf("%s: %q is longer than %d bytes", flag, v, maxValue)
			}
			if slices.Contains(values[:i], v) {
				return fmt.Errorf("%s: %q is listed twice", flag, v)
			}
		}
		all = append(all, cetypes.Expression{Dimensions: &cetypes.DimensionValues{Key: key, Values: slices.Clone(values)}})
		return nil
	}
	for _, id := range f.LinkedAccounts {
		if !accountIDRe.MatchString(id) {
			return nil, fmt.Errorf("-linked-accounts: %q is not a 12-digit AWS account ID", id)
		}
	}
	if err := dim("-linked-accounts", cetypes.DimensionLinkedAccount, f.LinkedAccounts); err != nil {
		return nil, err
	}
	if err := dim("-regions", cetypes.DimensionRegion, f.Regions); err != nil {
		return nil, err
	}
	if err := dim("-services", cetypes.DimensionService, f.Services); err != nil {
		return nil, err
	}
	for _, t := range f.Tags {
		key, values, err := splitCondition(t)
		if err != nil {
			return nil, fmt.Errorf("-tags: %w", err)
		}
		all = append(all, cetypes.Expression{Tags: &cetypes.TagValues{
			Key: aws.String(key), Values: values, MatchOptions: []cetypes.MatchOption{cetypes.MatchOptionEquals},
		}})
	}
	for _, c := range f.CostCategories {
		key, values, err := splitCondition(c)
		if err != nil {
			return nil, fmt.Errorf("-cost-categories: %w", err)
		}
		if err := checkCostCategoryKey(key); err != nil {
			return nil, fmt.Errorf("-cost-categories: %w", err)
		}
		all = append(all, cetypes.Expression{CostCategories: &cetypes.CostCategoryValues{
			Key: aws.String(key), Values: values, MatchOptions: []cetypes.MatchOption{cetypes.MatchOptionEquals},
		}})
	}
	if f.Expression != nil {
		if err := checkExpression(f.Expression); err != nil {
			return nil, fmt.Errorf("-filter-file: %w", err)
		}
		all = append(all, *f.Expression)
	}
	switch len(all) {
	case 0:
		return nil, nil
	case 1:
		return &all[0], nil
	}
	return &cetypes.Expression{And: all}, nil
}

// splitCondition splits key=value[,value...]: a key, and at least one value.
func splitCondition(v string) (string, []string, error) {
	key, rest, ok := strings.Cut(v, "=")
	key = strings.TrimSpace(key)
	values := splitList(rest)
	if !ok || key == "" || len(values) == 0 {
		return "", nil, fmt.Errorf("%q is not key=value[,value...], such as app=my or team=web,api", v)
	}
	if len(key) > maxValue {
		return "", nil, fmt.Errorf("the key %q is longer than %d bytes", key, maxValue)
	}
	for i, value := range values {
		if len(value) > maxValue {
			return "", nil, fmt.Errorf("%q is longer than %d bytes", value, maxValue)
		}
		if slices.Contains(values[:i], value) {
			return "", nil, fmt.Errorf("%s: %q is listed twice", key, value)
		}
	}
	return key, values, nil
}

// costCategoryKeyRe is the pattern of CostCategoryValues.Key, ^(?! )[\p{L}\p{N}\p{Z}-_]*(?<! )$, without the
// look-arounds RE2 lacks (checked apart), and with the length of 1 to 50 characters.
var costCategoryKeyRe = regexp.MustCompile(`^[\p{L}\p{N}\p{Z}\-_]{1,50}$`)

func checkCostCategoryKey(key string) error {
	if !costCategoryKeyRe.MatchString(key) || strings.HasPrefix(key, " ") || strings.HasSuffix(key, " ") {
		return fmt.Errorf("%q is not the name of a cost category: 1 to 50 letters, digits, spaces, - and _, not starting or ending with a space", key)
	}
	return nil
}

// LoadExpression reads a Cost Explorer Expression in the JSON of the API (And, Or, Not, Dimensions, Tags,
// CostCategories, ProductAttributes). An unknown key fails, and so does anything after the object.
func LoadExpression(path string) (*cetypes.Expression, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseExpression(b)
}

func parseExpression(b []byte) (*cetypes.Expression, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var e cetypes.Expression
	if err := dec.Decode(&e); err != nil {
		return nil, fmt.Errorf("not an Expression of Cost Explorer: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("not an Expression of Cost Explorer: more than one JSON value")
	}
	if err := checkExpression(&e); err != nil {
		return nil, err
	}
	return &e, nil
}

// The dimensions that GetCostAndUsage does not filter on, as the API reference of DimensionValues says.
var unfilterableDimensions = []cetypes.Dimension{
	cetypes.DimensionLinkedAccountName, cetypes.DimensionServiceCode, // CostCategoryRule only
	cetypes.DimensionAnomalyTotalImpactAbsolute, cetypes.DimensionAnomalyTotalImpactPercentage, // AnomalySubscription only
	cetypes.DimensionProductAttribute, // GetDimensionValues only: filter with ProductAttributes
}

// checkExpression checks e against the rules of GetCostAndUsage's API reference, so that a mistake fails the start
// rather than every billed request with a ValidationException.
func checkExpression(e *cetypes.Expression) error {
	_, err := checkNode(e, "$", 0)
	return err
}

// maxDepth bounds the nesting of an Expression, against a file that recurses without end.
const maxDepth = 32

// checkNode checks the expression at path, and returns whether it filters on SERVICE: such a filter must hold for the
// whole request, in every branch of an Or, and never inside a Not.
func checkNode(e *cetypes.Expression, path string, depth int) (bool, error) {
	if depth > maxDepth {
		return false, fmt.Errorf("%s: nested more than %d deep", path, maxDepth)
	}
	roots := 0
	for _, set := range []bool{e.And != nil, e.Or != nil, e.Not != nil, e.Dimensions != nil, e.Tags != nil, e.CostCategories != nil, e.ProductAttributes != nil} {
		if set {
			roots++
		}
	}
	if roots != 1 {
		return false, fmt.Errorf("%s: %d operators; an Expression has one of And, Or, Not, Dimensions, Tags, CostCategories, or ProductAttributes", path, roots)
	}
	switch {
	case e.And != nil, e.Or != nil:
		op, list := "And", e.And
		if e.Or != nil {
			op, list = "Or", e.Or
		}
		if len(list) == 0 {
			return false, fmt.Errorf("%s.%s: empty", path, op)
		}
		withService := 0
		for i := range list {
			s, err := checkNode(&list[i], fmt.Sprintf("%s.%s[%d]", path, op, i), depth+1)
			if err != nil {
				return false, err
			}
			if s {
				withService++
			}
		}
		if op == "Or" && withService > 0 && withService < len(list) {
			return false, fmt.Errorf("%s.Or: a SERVICE filter must be in every branch of an Or", path)
		}
		return withService > 0, nil
	case e.Not != nil:
		s, err := checkNode(e.Not, path+".Not", depth+1)
		if err != nil {
			return false, err
		}
		if s {
			return false, fmt.Errorf("%s.Not: Cost Explorer refuses a SERVICE filter inside Not; leave the services out with -exclude-services", path)
		}
		return false, nil
	case e.Dimensions != nil:
		d := e.Dimensions
		p := path + ".Dimensions"
		if !slices.Contains(d.Key.Values(), d.Key) || slices.Contains(unfilterableDimensions, d.Key) {
			return false, fmt.Errorf("%s: GetCostAndUsage does not filter on the dimension %q", p, d.Key)
		}
		if err := checkMatchOptions(p, d.MatchOptions, cetypes.MatchOptionEquals, cetypes.MatchOptionCaseSensitive); err != nil {
			return false, err
		}
		if err := checkValues(p, d.Values, true); err != nil {
			return false, err
		}
		return d.Key == cetypes.DimensionService, nil
	case e.Tags != nil:
		return false, checkKeyed(path+".Tags", e.Tags.Key, e.Tags.MatchOptions, e.Tags.Values, true)
	case e.CostCategories != nil:
		p := path + ".CostCategories"
		if e.CostCategories.Key != nil {
			if err := checkCostCategoryKey(*e.CostCategories.Key); err != nil {
				return false, fmt.Errorf("%s: %w", p, err)
			}
		}
		return false, checkKeyed(p, e.CostCategories.Key, e.CostCategories.MatchOptions, e.CostCategories.Values, true)
	default:
		p := path + ".ProductAttributes"
		pa := e.ProductAttributes
		if aws.ToString(pa.Key) == "" {
			return false, fmt.Errorf("%s: no Key", p)
		}
		if slices.Contains(pa.MatchOptions, cetypes.MatchOptionCaseSensitive) && !slices.Contains(pa.MatchOptions, cetypes.MatchOptionEquals) {
			return false, fmt.Errorf("%s: CASE_SENSITIVE goes only with EQUALS", p)
		}
		return false, checkKeyed(p, pa.Key, pa.MatchOptions, pa.Values, false)
	}
}

// checkKeyed checks TagValues, CostCategoryValues, and ProductAttributeValues: ABSENT goes without Values, anything
// else with a Key and Values. keyOptional allows ABSENT without a Key, for the costs with no tag or cost category.
func checkKeyed(path string, key *string, opts []cetypes.MatchOption, values []string, keyOptional bool) error {
	if err := checkMatchOptions(path, opts, cetypes.MatchOptionEquals, cetypes.MatchOptionAbsent, cetypes.MatchOptionCaseSensitive); err != nil {
		return err
	}
	if len(aws.ToString(key)) > maxValue {
		return fmt.Errorf("%s: the Key is longer than %d bytes", path, maxValue)
	}
	if slices.Contains(opts, cetypes.MatchOptionAbsent) {
		if len(values) > 0 {
			return fmt.Errorf("%s: ABSENT goes without Values", path)
		}
		if !keyOptional && aws.ToString(key) == "" {
			return fmt.Errorf("%s: no Key", path)
		}
		return nil
	}
	if aws.ToString(key) == "" {
		return fmt.Errorf("%s: no Key: without ABSENT, a Key and Values are required", path)
	}
	return checkValues(path, values, true)
}

func checkMatchOptions(path string, opts []cetypes.MatchOption, allowed ...cetypes.MatchOption) error {
	for _, o := range opts {
		if !slices.Contains(allowed, o) {
			return fmt.Errorf("%s: GetCostAndUsage does not take the match option %q here; it takes %v", path, o, allowed)
		}
	}
	return nil
}

func checkValues(path string, values []string, required bool) error {
	if required && len(values) == 0 {
		return fmt.Errorf("%s: no Values", path)
	}
	for _, v := range values {
		if len(v) > maxValue {
			return fmt.Errorf("%s: the value %q is longer than %d bytes", path, v, maxValue)
		}
	}
	return nil
}
