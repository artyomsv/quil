package config

import (
	"math"
	"reflect"
)

// MergeChanged copies onto fresh every setting of current that differs from
// launch, and nothing else. It is the TUI's exit save: fresh is config.toml
// read again at exit, launch the copy handed to the Model at start, current
// the Model's copy now. A setting another writer (the browser, another TUI, a
// remote install) stored meanwhile survives unless THIS TUI changed the same
// one.
//
// A struct is walked into. Scalars compare as values (two NaN floats count as
// equal).
//
// A slice or a map is NEVER copied: whole, it would undo what others changed in
// it since the launch, and from two lists nobody can tell an entry that this TUI
// removed from one that another TUI added. A change of a list is an operation
// on one entry instead. ops are those that could not be saved when the user
// made them, and are done again on fresh, in order.
//
// A leaf set and then restored by the TUI compares equal to launch, so the
// fresh value wins: the TUI did not change it in total.
//
// Sandbox.Auth and Sandbox.SharedClaudeConfig are ONE choice: the sign-in
// row writes both, and token + shared is the pair it exists to never write.
// A change to either carries both, or the browser's "token" under this TUI's
// "shared" (which leaves Auth at launch) lands as exactly that pair.
func MergeChanged(fresh *Config, launch, current Config, ops []DestinationOp) {
	mergeValue(reflect.ValueOf(fresh).Elem(), reflect.ValueOf(launch), reflect.ValueOf(current))
	if launch.Sandbox.Auth != current.Sandbox.Auth || launch.Sandbox.SharedClaudeConfig != current.Sandbox.SharedClaudeConfig {
		fresh.Sandbox.Auth = current.Sandbox.Auth
		fresh.Sandbox.SharedClaudeConfig = current.Sandbox.SharedClaudeConfig
	}
	for _, op := range ops {
		op.Apply(fresh)
	}
}

func mergeValue(dst, launch, cur reflect.Value) {
	if dst.Kind() == reflect.Struct {
		for i := 0; i < dst.NumField(); i++ {
			if !dst.Type().Field(i).IsExported() {
				continue
			}
			mergeValue(dst.Field(i), launch.Field(i), cur.Field(i))
		}
		return
	}
	if k := dst.Kind(); k == reflect.Slice || k == reflect.Map || leafEqual(launch, cur) {
		return
	}
	dst.Set(cur)
}

func leafEqual(a, b reflect.Value) bool {
	if a.Kind() == reflect.Float32 || a.Kind() == reflect.Float64 {
		x, y := a.Float(), b.Float()
		return x == y || (math.IsNaN(x) && math.IsNaN(y))
	}
	return reflect.DeepEqual(a.Interface(), b.Interface())
}

// copyRef returns v with a new backing slice or map; any other value as is.
func copyRef(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(out, v)
		return out
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		it := v.MapRange()
		for it.Next() {
			out.SetMapIndex(it.Key(), it.Value())
		}
		return out
	}
	return v
}

// Clone returns c with its own slices and maps, so the launch copy the exit
// save compares against cannot change under it.
func Clone(c Config) Config {
	out := c
	cloneRefs(reflect.ValueOf(&out).Elem())
	return out
}

func cloneRefs(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				cloneRefs(v.Field(i))
			}
		}
	case reflect.Slice, reflect.Map:
		v.Set(copyRef(v))
	}
}
