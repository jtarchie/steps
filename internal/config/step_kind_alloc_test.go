package config

import (
	"reflect"
	"testing"
)

// Kind is asked several times per step by every walk of a pipeline, and a Step is ~1KB: when its receiver escaped, each call was a heap copy and half a daemon's CPU.
func TestStepKindDoesNotAllocate(t *testing.T) {
	step := Step{Task: "build"}

	allocs := testing.AllocsPerRun(100, func() {
		_, _ = step.Kind()
	})
	if allocs != 0 {
		t.Fatalf("Step.Kind allocated %v times a call, want 0", allocs)
	}
}

// Kind tests the fields itself rather than through the table's isSet funcs (an indirect call makes the step escape), so this holds the two to each other: every `kind:` field on Step, set alone, is that kind by both.
func TestStepKindAgreesWithTheKindTable(t *testing.T) {
	t.Parallel()

	fields := reflect.TypeFor[Step]()
	tagged := 0

	for i := range fields.NumField() {
		want, ok := fields.Field(i).Tag.Lookup("kind")
		if !ok {
			continue
		}

		tagged++

		var step Step

		field := reflect.ValueOf(&step).Elem().Field(i)

		setNonZero(t, fields.Field(i).Name, field)

		got, ok := step.Kind()
		if !ok || string(got) != want {
			t.Errorf("Kind() with only %s set = %q, %v; want %q", fields.Field(i).Name, got, ok, want)
		}

		if set := step.kindFieldsSet(); len(set) != 1 || set[0] != want {
			t.Errorf("the kind table with only %s set = %v, want [%s]", fields.Field(i).Name, set, want)
		}

		step.LoadVar, step.Task = "x", "x"
		if _, ok := step.Kind(); ok {
			t.Errorf("Kind() with %s and two more set reported one kind", fields.Field(i).Name)
		}
	}

	if tagged != len(stepKinds) {
		t.Fatalf("Step has %d kind: fields and the table %d rows", tagged, len(stepKinds))
	}
}

func setNonZero(t *testing.T, name string, field reflect.Value) {
	t.Helper()

	switch field.Kind() { //nolint:exhaustive // the kinds a kind: field has
	case reflect.String:
		field.SetString("x")
	case reflect.Pointer:
		field.Set(reflect.New(field.Type().Elem()))
	case reflect.Slice:
		field.Set(reflect.MakeSlice(field.Type(), 0, 0))
	default:
		t.Fatalf("kind field %s is a %s, which this test cannot set", name, field.Kind())
	}
}
