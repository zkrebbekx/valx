// Package valx validates the *values* of a struct's fields against rules
// declared in a `valx` struct tag — a small, zero-dependency, reflection-based
// validator in the spirit of go-playground/validator (v10), covering the
// common cases without the dependency footprint.
//
//	type SignupRequest struct {
//		Username string   `valx:"required,min=3,max=20"`
//		Role     string   `valx:"oneof=admin editor viewer"`
//		Age      int      `valx:"gt=0,lt=130"`
//		Tags     []string `valx:"max=5"`
//	}
//
//	func Handle(r SignupRequest) error {
//		if err := valx.Validate(r); err != nil {
//			return err // "valx: Username must be at least 3 characters; Role must be one of [admin editor viewer]"
//		}
//		...
//	}
//
// [Validate] walks every exported field, applies the rules in its `valx` tag,
// and recurses into nested structs (and structs reachable through pointers,
// slices, arrays, and maps) so a single call validates an entire request
// graph. All violations are collected and returned together as
// [ValidationErrors], rather than stopping at the first failure.
//
// Supported rules:
//
//	required    zero value not allowed (any kind; for a pointer, nil is the zero value)
//	oneof=a b c value's formatted form must equal one of the space-separated tokens
//	min=N       string: at least N runes; number: >= N; slice/array/map: at least N elements
//	max=N       string: at most N runes; number: <= N; slice/array/map: at most N elements
//	len=N       string: exactly N runes; number: == N; slice/array/map: exactly N elements
//	gt=N        number: strictly greater than N
//	lt=N        number: strictly less than N
//
// A rule that does not apply to a field's kind (e.g. min on a bool) is
// silently skipped, the same convention [github.com/zkrebbekx/depx] uses for
// dependency checks — a tag is written once for a type used in many contexts,
// and not every rule need apply to every kind it might see.
//
// A tag whose syntax is malformed — an unknown rule name, or a parameter that
// doesn't parse as a number where one is required — is a programmer error,
// not a data error: it can never be fixed by different input, only by
// editing the tag. Validate returns it as an error that wraps [ErrBadTag],
// not as [ValidationErrors], so a caller can tell the two apart and a typo
// in a tag cannot crash a server.
package valx

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Rule names, as written in a tag.
const (
	ruleRequired = "required"
	ruleOneOf    = "oneof"
	ruleMin      = "min"
	ruleMax      = "max"
	ruleLen      = "len"
	ruleGT       = "gt"
	ruleLT       = "lt"
)

// ErrBadTag wraps the error Validate returns for a malformed tag: an unknown
// rule, a missing parameter, or a non-numeric parameter.
var ErrBadTag = errors.New("valx: malformed tag")

// ErrNotStruct wraps the error Validate returns when its argument is not a
// struct or a non-nil pointer to one.
var ErrNotStruct = errors.New("valx: Validate requires a struct or a non-nil pointer to one")

// FieldError reports a single rule violation.
type FieldError struct {
	// Field is the dotted/indexed path to the field, e.g. "Address.City" or
	// "Tags[2]".
	Field string
	// Tag is the rule name that failed (e.g. "min", "oneof").
	Tag string
	// Param is the rule's parameter as written in the tag (e.g. "3", or
	// "admin editor viewer" for oneof). Empty for "required".
	Param string
}

func (e FieldError) Error() string {
	switch e.Tag {
	case ruleRequired:
		return e.Field + " is required"
	case ruleOneOf:
		return fmt.Sprintf("%s must be one of [%s]", e.Field, e.Param)
	case ruleMin:
		return fmt.Sprintf("%s must be at least %s", e.Field, e.Param)
	case ruleMax:
		return fmt.Sprintf("%s must be at most %s", e.Field, e.Param)
	case ruleLen:
		return fmt.Sprintf("%s must have length %s", e.Field, e.Param)
	case ruleGT:
		return fmt.Sprintf("%s must be greater than %s", e.Field, e.Param)
	case ruleLT:
		return fmt.Sprintf("%s must be less than %s", e.Field, e.Param)
	default:
		return fmt.Sprintf("%s failed %s=%s", e.Field, e.Tag, e.Param)
	}
}

// ValidationErrors collects every [FieldError] found by [Validate], in
// field-declaration order. It implements error.
type ValidationErrors []FieldError

func (e ValidationErrors) Error() string {
	msgs := make([]string, len(e))
	for i, fe := range e {
		msgs[i] = fe.Error()
	}
	return "valx: " + strings.Join(msgs, "; ")
}

// Validate checks every exported field of s against its `valx` tag, s must
// be a struct or a non-nil pointer to one. It returns nil if every rule
// passes, or a non-nil [ValidationErrors] naming every violation found. A
// malformed tag returns an error that wraps [ErrBadTag], and an argument that
// is not a struct returns an error that wraps [ErrNotStruct].
//
// Validate performs only reads and holds no state, so it is safe to call
// concurrently.
func Validate[T any](s T) error {
	return ValidateWith(s, "valx")
}

// ValidateWith is like [Validate] but reads rules from the struct tag named
// tagKey instead of "valx". It lets one struct carry two independent rule sets —
// for example a "valx" tag for hard constraints and another key for soft ones —
// each validated separately. An empty tagKey defaults to "valx".
func ValidateWith[T any](s T, tagKey string) error {
	if tagKey == "" {
		tagKey = "valx"
	}
	v := reflect.ValueOf(s)
	if !v.IsValid() {
		return fmt.Errorf("%w: got a nil value", ErrNotStruct)
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return fmt.Errorf("%w: got a nil %T", ErrNotStruct, s)
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return fmt.Errorf("%w: got %s", ErrNotStruct, v.Kind())
	}

	w := walker{tagKey: tagKey}
	w.walkStruct(v, "")
	if w.bad != nil {
		return w.bad
	}
	if len(w.errs) > 0 {
		return w.errs
	}
	return nil
}

// MustValidate is like [Validate] but panics on any violation. Use it where
// a malformed value should stop the program rather than be reported.
func MustValidate[T any](s T) {
	if err := Validate(s); err != nil {
		panic(err)
	}
}

// walker collects violations while it walks a value. bad holds the first
// malformed tag; once it is set the walk stops adding work.
type walker struct {
	tagKey string
	errs   ValidationErrors
	bad    error
}

func (w *walker) walkStruct(v reflect.Value, prefix string) {
	t := v.Type()
	for i := range t.NumField() {
		if w.bad != nil {
			return
		}
		f := t.Field(i)
		tag := f.Tag.Get(w.tagKey)
		if !f.IsExported() || tag == "-" {
			continue
		}
		path := f.Name
		if prefix != "" {
			path = prefix + "." + f.Name
		}
		w.walkField(v.Field(i), path, tag)
	}
}

func (w *walker) walkField(fv reflect.Value, path, tag string) {
	rules, err := parseRules(tag, path)
	if err != nil {
		w.bad = err
		return
	}
	if fv.Kind() == reflect.Pointer {
		if fv.IsNil() {
			if hasRule(rules, ruleRequired) {
				w.errs = append(w.errs, FieldError{Field: path, Tag: ruleRequired})
			}
			return
		}
		fv = fv.Elem()
	}
	for _, r := range rules {
		fe, failed, err := checkRule(fv, path, r)
		if err != nil {
			w.bad = err
			return
		}
		if failed {
			w.errs = append(w.errs, fe)
		}
	}
	w.walkValue(fv, path)
}

// walkValue recurses into structs reachable from fv: directly, through a
// slice/array/map of structs, or through pointers to either.
func (w *walker) walkValue(fv reflect.Value, path string) {
	switch fv.Kind() {
	case reflect.Struct:
		w.walkStruct(fv, path)
	case reflect.Slice, reflect.Array:
		for i := range fv.Len() {
			if elem := indirect(fv.Index(i)); elem.Kind() == reflect.Struct {
				w.walkStruct(elem, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	case reflect.Map:
		for _, k := range fv.MapKeys() {
			if elem := indirect(fv.MapIndex(k)); elem.Kind() == reflect.Struct {
				w.walkStruct(elem, fmt.Sprintf("%s[%v]", path, k.Interface()))
			}
		}
	default:
	}
}

func indirect(v reflect.Value) reflect.Value {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return v
		}
		v = v.Elem()
	}
	return v
}

// rule is one parsed clause of a `valx` tag, e.g. min=3 -> {Name: "min", Param: "3"}.
type rule struct {
	Name  string
	Param string
}

func hasRule(rules []rule, name string) bool {
	for _, r := range rules {
		if r.Name == name {
			return true
		}
	}
	return false
}

// isKnownRule reports whether name is a rule. parseRules checks every name, so
// a typo is reported, not silently skipped.
func isKnownRule(name string) bool {
	switch name {
	case ruleRequired, ruleOneOf, ruleMin, ruleMax, ruleLen, ruleGT, ruleLT:
		return true
	default:
		return false
	}
}

func parseRules(tag, path string) ([]rule, error) {
	if tag == "" {
		return nil, nil
	}
	clauses := strings.Split(tag, ",")
	rules := make([]rule, 0, len(clauses))
	for _, c := range clauses {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		name, param, _ := strings.Cut(c, "=")
		if !isKnownRule(name) {
			return nil, fmt.Errorf("%w: %s: unknown rule %q in tag %q", ErrBadTag, path, name, tag)
		}
		if name != ruleRequired && param == "" {
			return nil, fmt.Errorf("%w: %s: rule %q requires a parameter in tag %q", ErrBadTag, path, name, tag)
		}
		rules = append(rules, rule{Name: name, Param: param})
	}
	return rules, nil
}

// checkRule applies r to fv. failed reports a violation, described by fe; err
// reports a malformed rule.
func checkRule(fv reflect.Value, path string, r rule) (fe FieldError, failed bool, err error) {
	fe = FieldError{Field: path, Tag: r.Name, Param: r.Param}
	switch r.Name {
	case ruleRequired:
		fe.Param = ""
		return fe, fv.IsZero(), nil
	case ruleOneOf:
		return fe, !checkOneOf(fv, r.Param), nil
	default:
	}
	n, err := parseFloatParam(path, r)
	if err != nil {
		return FieldError{}, false, err
	}
	// min, max and len measure a size; gt and lt compare a number.
	measure := countOf
	if r.Name == ruleGT || r.Name == ruleLT {
		measure = numericOf
	}
	got, ok := measure(fv)
	return fe, ok && violates(r.Name, got, n), nil
}

// violates reports whether got breaks the numeric rule name against want.
func violates(name string, got, want float64) bool {
	switch name {
	case ruleMin:
		return got < want
	case ruleMax:
		return got > want
	case ruleLen:
		return got != want
	case ruleGT:
		return got <= want
	default: // ruleLT
		return got >= want
	}
}

func parseFloatParam(path string, r rule) (float64, error) {
	n, err := strconv.ParseFloat(r.Param, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: rule %q has a non-numeric parameter %q", ErrBadTag, path, r.Name, r.Param)
	}
	return n, nil
}

// countOf reports the "size" of fv for min/max/len: rune count for strings,
// numeric value for numbers, element count for slices/arrays/maps. ok is
// false for kinds none of those rules apply to, so the caller skips silently.
func countOf(fv reflect.Value) (float64, bool) {
	switch fv.Kind() {
	case reflect.String:
		return float64(utf8.RuneCountInString(fv.String())), true
	case reflect.Slice, reflect.Array, reflect.Map:
		return float64(fv.Len()), true
	default:
		return numericOf(fv)
	}
}

// numericOf reports fv's value as a float64 for int/uint/float kinds only.
func numericOf(fv reflect.Value) (float64, bool) {
	switch fv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(fv.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return float64(fv.Uint()), true
	case reflect.Float32, reflect.Float64:
		return fv.Float(), true
	default:
		return 0, false
	}
}

func checkOneOf(fv reflect.Value, param string) bool {
	tokens := strings.Fields(param)
	switch fv.Kind() {
	case reflect.String:
		s := fv.String()
		return slices.Contains(tokens, s)
	default:
		val, ok := numericOf(fv)
		if !ok {
			// oneof doesn't apply to this kind; treat as a no-op pass,
			// consistent with other rules skipping kinds they don't cover.
			return true
		}
		for _, tok := range tokens {
			n, err := strconv.ParseFloat(tok, 64)
			if err == nil && n == val {
				return true
			}
		}
		return false
	}
}
