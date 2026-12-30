package db

import (
	"database/sql/driver"
	"fmt"
	"slices"
	"strings"

	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
	"modernc.org/sqlite"
)

// textContainsFunction is the SQL function that checks whether a text column
// contains a search term, ignoring Unicode case. It returns 0 for NULL values.
const textContainsFunction = "text_contains"

// textEqualFoldFunction is the SQL function that checks whether a text value
// equals a search term, ignoring Unicode case. It returns 0 for NULL values.
const textEqualFoldFunction = "text_equal_fold"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(textContainsFunction, 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		term, ok := args[1].(string)
		if !ok {
			return nil, fmt.Errorf("calling %s: term is %T, not text", textContainsFunction, args[1])
		}
		switch value := args[0].(type) {
		case nil:
			return int64(0), nil
		case string:
			if strings.Contains(strings.ToLower(value), strings.ToLower(term)) {
				return int64(1), nil
			}
			return int64(0), nil
		default:
			return nil, fmt.Errorf("calling %s: value is %T, not text", textContainsFunction, args[0])
		}
	})
	sqlite.MustRegisterDeterministicScalarFunction(textEqualFoldFunction, 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		term, ok := args[1].(string)
		if !ok {
			return nil, fmt.Errorf("calling %s: term is %T, not text", textEqualFoldFunction, args[1])
		}
		switch value := args[0].(type) {
		case nil:
			return int64(0), nil
		case string:
			if strings.EqualFold(value, term) {
				return int64(1), nil
			}
			return int64(0), nil
		default:
			return nil, fmt.Errorf("calling %s: value is %T, not text", textEqualFoldFunction, args[0])
		}
	})
}

// testCaseTagsText converts test_cases.tags to TEXT so json_valid, json_type
// and json_each handle rows stored as either TEXT or UTF-8 JSON BLOB.
const testCaseTagsText = "CAST(tc.tags AS TEXT)"

const (
	findingLinkUnionSQL = `(SELECT finding_id, request_id FROM finding_requests UNION SELECT frt.finding_id, frr.request_id FROM finding_retest_requests frr JOIN finding_retests frt ON frt.id = frr.retest_id)`

	findingAnyMemberSQL = `request.id IN (SELECT request_id FROM finding_requests UNION SELECT request_id FROM finding_retest_requests)`

	findingMemberSQL = `request.id IN (SELECT fr.request_id FROM ` + findingLinkUnionSQL + ` fr WHERE fr.finding_id = ?)`

	findingTextWhereSQL = textContainsFunction + "(f.title, ?) OR " +
		textContainsFunction + "(f.writeup, ?) OR " +
		textContainsFunction + "(f.treatment_plan, ?) OR " +
		textContainsFunction + "(f.cvss_vector, ?) OR " +
		"EXISTS (SELECT 1 FROM finding_retests frt WHERE frt.finding_id = f.id AND " + textContainsFunction + "(frt.note, ?))"

	findingRegexWhereSQL = regexMatchFunction + "(NULLIF(f.title, ''), ?) OR " +
		regexMatchFunction + "(NULLIF(f.writeup, ''), ?) OR " +
		regexMatchFunction + "(NULLIF(f.treatment_plan, ''), ?) OR " +
		regexMatchFunction + "(NULLIF(f.cvss_vector, ''), ?) OR " +
		"EXISTS (SELECT 1 FROM finding_retests frt WHERE frt.finding_id = f.id AND " + regexMatchFunction + "(NULLIF(frt.note, ''), ?))"

	testCaseTextWhereSQL = textContainsFunction + "(tc.title, ?) OR " +
		textContainsFunction + "(tc.description, ?) OR " +
		textContainsFunction + "(tc.category, ?) OR " +
		textContainsFunction + "(tc.note, ?) OR " +
		"(CASE WHEN json_valid(" + testCaseTagsText + ") AND json_type(" + testCaseTagsText + ") = 'array' " +
		"THEN EXISTS (SELECT 1 FROM json_each(" + testCaseTagsText + ") je WHERE je.type = 'text' AND " + textContainsFunction + "(je.value, ?)) " +
		"ELSE 0 END)"

	testCaseRegexWhereSQL = regexMatchFunction + "(NULLIF(tc.title, ''), ?) OR " +
		regexMatchFunction + "(NULLIF(tc.description, ''), ?) OR " +
		regexMatchFunction + "(NULLIF(tc.category, ''), ?) OR " +
		regexMatchFunction + "(NULLIF(tc.note, ''), ?) OR " +
		"(CASE WHEN json_valid(" + testCaseTagsText + ") AND json_type(" + testCaseTagsText + ") = 'array' " +
		"THEN EXISTS (SELECT 1 FROM json_each(" + testCaseTagsText + ") je WHERE je.type = 'text' AND " + regexMatchFunction + "(je.value, ?)) " +
		"ELSE 0 END)"

	testCaseTagsPresentWhereSQL = "CASE WHEN json_valid(" + testCaseTagsText + ") AND json_type(" + testCaseTagsText + ") = 'array' " +
		"THEN EXISTS (SELECT 1 FROM json_each(" + testCaseTagsText + ") je WHERE je.type = 'text') ELSE 0 END"

	testCaseTagsMatchWhereSQL = "CASE WHEN json_valid(" + testCaseTagsText + ") AND json_type(" + testCaseTagsText + ") = 'array' " +
		"THEN EXISTS (SELECT 1 FROM json_each(" + testCaseTagsText + ") je WHERE je.type = 'text' AND " + textEqualFoldFunction + "(je.value, ?)) ELSE 0 END"

	testCaseTagsRegexWhereSQL = "CASE WHEN json_valid(" + testCaseTagsText + ") AND json_type(" + testCaseTagsText + ") = 'array' " +
		"THEN EXISTS (SELECT 1 FROM json_each(" + testCaseTagsText + ") je WHERE je.type = 'text' AND " + regexMatchFunction + "(je.value, ?)) ELSE 0 END"
)

// findingTextSearch selects the ids of pairs linked to a finding (directly or
// through one of its retests) whose title, writeup, treatment_plan, cvss_vector,
// or retest note contains term (case-insensitive).
func (t *queryTranslator) findingTextSearch(term string) string {
	t.bind(term, term, term, term, term)
	return "SELECT fr.request_id FROM " + findingLinkUnionSQL + " fr JOIN findings f ON f.id = fr.finding_id WHERE " + findingTextWhereSQL
}

// testCaseTextSearch selects the ids of pairs linked to a test case whose
// title, description, category, tags (JSON array elements) or note contains
// term (case-insensitive).
func (t *queryTranslator) testCaseTextSearch(term string) string {
	t.bind(term, term, term, term, term)
	return "SELECT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE " + testCaseTextWhereSQL
}

// validateMemberPath checks that path is empty or names one of the members of
// field.
func (t *queryTranslator) validateMemberPath(lhs *expr.Expr, field string, path []string, members ...string) error {
	switch {
	case len(path) == 0:
		return nil
	case !slices.Contains(members, path[0]):
		return t.errorAt(lhs, "field %q has no member %q", field, path[0])
	case len(path) > 1:
		return t.errorAt(lhs, "field %q has no member %q", field+"."+path[0], path[1])
	}
	return nil
}

func (t *queryTranslator) findingHas(e, lhs, rhs *expr.Expr, path []string) (string, error) {
	if err := t.validateMemberPath(lhs, "finding", path, "severity", "cvss_score"); err != nil {
		return "", err
	}
	if len(path) == 1 {
		switch path[0] {
		case "severity":
			return "", t.errorAt(e, "operator : is not supported on finding.severity; use = or !=, with * at the start or end")
		case "cvss_score":
			return "", t.errorAt(e, "operator : is not supported on finding.cvss_score; use = or another comparison")
		}
	}
	if rhs.GetConstExpr().GetStringValue() == "*" && t.sourceToken(rhs) == "*" {
		t.recordFindingProbe("1", nil)
		return findingAnyMemberSQL, nil
	}
	term, ok := t.textTerm(rhs)
	if !ok {
		return "", t.errorAt(rhs, "expected text to search for, for example finding:\"IDOR\"")
	}
	if term == "" {
		return "", t.errorAt(rhs, "text term cannot be empty; use finding:* to match pairs linked to any finding")
	}
	t.recordFindingProbe(findingTextWhereSQL, []any{term, term, term, term, term})
	return "request.id IN (" + t.findingTextSearch(term) + ")", nil
}

func (t *queryTranslator) findingComparison(e *expr.Expr, op string, lhs, rhs *expr.Expr, path []string) (string, error) {
	if err := t.validateMemberPath(lhs, "finding", path, "severity", "cvss_score"); err != nil {
		return "", err
	}
	if len(path) == 0 {
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on finding; use =, !=, or finding:*", op)
		}
		id, err := t.linkTargetID(rhs, "finding", findingLinks.noun)
		if err != nil {
			return "", err
		}
		if op == "=" {
			t.recordFindingProbe("fr.finding_id = ?", []any{id})
		}
		t.bind(id)
		return negate(op, findingMemberSQL), nil
	}
	switch path[0] {
	case "severity":
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on finding.severity; use = or !=", op)
		}
		value, ok := literalText(rhs)
		if !ok {
			return "", t.errorAt(rhs, "finding.severity needs a text value, for example finding.severity = \"high\"")
		}
		argStart := len(t.args)
		inner := t.matchExactText("f.severity", true, value)
		if op == "=" {
			t.recordFindingProbe(inner, t.args[argStart:])
		}
		cond := "request.id IN (SELECT fr.request_id FROM " + findingLinkUnionSQL + " fr JOIN findings f ON f.id = fr.finding_id WHERE " + inner + ")"
		return negate(op, cond), nil
	case "cvss_score":
		value, err := t.numberLiteral(rhs, "finding.cvss_score")
		if err != nil {
			return "", err
		}
		t.bind(value)
		if op == "!=" {
			return negate(op, "request.id IN (SELECT fr.request_id FROM "+findingLinkUnionSQL+" fr JOIN findings f ON f.id = fr.finding_id WHERE f.cvss_score = ?)"), nil
		}
		t.recordFindingProbe("f.cvss_score "+op+" ?", []any{value})
		return "request.id IN (SELECT fr.request_id FROM " + findingLinkUnionSQL + " fr JOIN findings f ON f.id = fr.finding_id WHERE f.cvss_score " + op + " ?)", nil
	}
	return "", t.errorAt(lhs, "field %q has no member %q", "finding", path[0])
}

func (t *queryTranslator) findingRegex(lhs *expr.Expr, pattern string, path []string) (string, error) {
	if len(path) == 0 {
		t.recordFindingProbe(findingRegexWhereSQL, []any{pattern, pattern, pattern, pattern, pattern})
		t.bind(pattern, pattern, pattern, pattern, pattern)
		return "request.id IN (SELECT fr.request_id FROM " + findingLinkUnionSQL + " fr JOIN findings f ON f.id = fr.finding_id WHERE " + findingRegexWhereSQL + ")", nil
	}
	switch path[0] {
	case "severity":
		inner := regexMatchFunction + "(NULLIF(f.severity, ''), ?)"
		t.recordFindingProbe(inner, []any{pattern})
		t.bind(pattern)
		return "request.id IN (SELECT fr.request_id FROM " + findingLinkUnionSQL + " fr JOIN findings f ON f.id = fr.finding_id WHERE " + inner + ")", nil
	case "cvss_score":
		return "", t.errorAt(lhs, "regex is not supported on finding.cvss_score; use it on a text field such as host or path, or on status_code")
	}
	return "", t.errorAt(lhs, "field %q has no member %q", "finding", path[0])
}

// numberLiteral returns the numeric value of an integer or floating-point
// constant expression.
func (t *queryTranslator) numberLiteral(e *expr.Expr, name string) (float64, error) {
	constant := e.GetConstExpr()
	if constant == nil {
		return 0, t.errorAt(e, "%s needs a number, for example %s >= 7.0", name, name)
	}
	switch v := constant.GetConstantKind().(type) {
	case *expr.Constant_Int64Value:
		return float64(v.Int64Value), nil
	case *expr.Constant_Uint64Value:
		return float64(v.Uint64Value), nil
	case *expr.Constant_DoubleValue:
		return v.DoubleValue, nil
	default:
		return 0, t.errorAt(e, "%s needs a number, for example %s >= 7.0", name, name)
	}
}

func (t *queryTranslator) testCaseHas(e, lhs, rhs *expr.Expr, path []string) (string, error) {
	if err := t.validateMemberPath(lhs, "test_case", path, "category", "tags"); err != nil {
		return "", err
	}
	if len(path) == 1 {
		switch path[0] {
		case "category":
			return "", t.errorAt(e, "operator : is not supported on test_case.category; use = or !=, with * at the start or end")
		case "tags":
			if rhs.GetConstExpr().GetStringValue() == "*" && t.sourceToken(rhs) == "*" {
				t.recordTestCaseProbe(testCaseTagsPresentWhereSQL, nil)
				return "request.id IN (SELECT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE " +
					testCaseTagsPresentWhereSQL + ")", nil
			}
			term, ok := t.textTerm(rhs)
			if !ok {
				return "", t.errorAt(rhs, "expected a tag to search for, for example test_case.tags:\"owasp\"")
			}
			if term == "" {
				return "", t.errorAt(rhs, "tag cannot be empty; use test_case.tags:* to match pairs linked to any tagged test case")
			}
			t.recordTestCaseProbe(testCaseTagsMatchWhereSQL, []any{term})
			t.bind(term)
			return "request.id IN (SELECT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE " +
				testCaseTagsMatchWhereSQL + ")", nil
		}
	}
	if rhs.GetConstExpr().GetStringValue() == "*" && t.sourceToken(rhs) == "*" {
		t.recordTestCaseProbe("1", nil)
		return testCaseLinks.anyMember(), nil
	}
	term, ok := t.textTerm(rhs)
	if !ok {
		return "", t.errorAt(rhs, "expected text to search for, for example test_case:\"oauth\"")
	}
	if term == "" {
		return "", t.errorAt(rhs, "text term cannot be empty; use test_case:* to match pairs linked to any test case")
	}
	t.recordTestCaseProbe(testCaseTextWhereSQL, []any{term, term, term, term, term})
	return "request.id IN (" + t.testCaseTextSearch(term) + ")", nil
}

func (t *queryTranslator) testCaseComparison(e *expr.Expr, op string, lhs, rhs *expr.Expr, path []string) (string, error) {
	if err := t.validateMemberPath(lhs, "test_case", path, "category", "tags"); err != nil {
		return "", err
	}
	if len(path) == 0 {
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on test_case; use =, !=, or test_case:*", op)
		}
		id, err := t.linkTargetID(rhs, "test_case", testCaseLinks.noun)
		if err != nil {
			return "", err
		}
		if op == "=" {
			t.recordTestCaseProbe("tcr.test_case_id = ?", []any{id})
		}
		t.bind(id)
		return negate(op, testCaseLinks.member()), nil
	}
	switch path[0] {
	case "category":
		if op != "=" && op != "!=" {
			return "", t.errorAt(e, "operator %s is not supported on test_case.category; use = or !=", op)
		}
		value, ok := literalText(rhs)
		if !ok {
			return "", t.errorAt(rhs, "test_case.category needs a text value, for example test_case.category = \"Authentication\"")
		}
		argStart := len(t.args)
		inner := t.matchExactText("tc.category", false, value)
		if op == "=" {
			t.recordTestCaseProbe(inner, t.args[argStart:])
		}
		cond := "request.id IN (SELECT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE " + inner + ")"
		return negate(op, cond), nil
	case "tags":
		return "", t.errorAt(e, "operator %s is not supported on test_case.tags; use :, for example test_case.tags:\"owasp\" or test_case.tags:*", op)
	}
	return "", t.errorAt(lhs, "field %q has no member %q", "test_case", path[0])
}

func (t *queryTranslator) testCaseRegex(lhs *expr.Expr, pattern string, path []string) (string, error) {
	if len(path) == 0 {
		t.recordTestCaseProbe(testCaseRegexWhereSQL, []any{pattern, pattern, pattern, pattern, pattern})
		t.bind(pattern, pattern, pattern, pattern, pattern)
		return "request.id IN (SELECT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE " + testCaseRegexWhereSQL + ")", nil
	}
	switch path[0] {
	case "category":
		inner := regexMatchFunction + "(NULLIF(tc.category, ''), ?)"
		t.recordTestCaseProbe(inner, []any{pattern})
		t.bind(pattern)
		return "request.id IN (SELECT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE " + inner + ")", nil
	case "tags":
		t.recordTestCaseProbe(testCaseTagsRegexWhereSQL, []any{pattern})
		t.bind(pattern)
		return "request.id IN (SELECT tcr.request_id FROM test_case_requests tcr JOIN test_cases tc ON tc.id = tcr.test_case_id WHERE " + testCaseTagsRegexWhereSQL + ")", nil
	}
	return "", t.errorAt(lhs, "field %q has no member %q", "test_case", path[0])
}
