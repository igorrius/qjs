package qjs_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/igorrius/qjs"
	"github.com/stretchr/testify/require"
)

// Strings cross the WASM boundary in both directions on every call: Go
// copies them in (NewString, ParseJSON, property names, code to eval) and
// reads them out (String, JSONStringify, atoms). None of those copies may
// stay behind. Before the fixes each step below left its string in WASM
// memory, so a busy runtime only grew.
func TestStringsDoNotLeak(t *testing.T) {
	rt := must(qjs.New())
	defer rt.Close()

	ctx := rt.Context()
	big := strings.Repeat("Ввід 1 power/1 ", 2000) // ~32 KiB, ASCII and Cyrillic

	ctx.SetFunc("host", func(this *qjs.This) (*qjs.Value, error) {
		args := this.Args()
		defer func() {
			for _, a := range args {
				a.Free()
			}
		}()

		_ = args[0].String()

		return this.Context().NewString(`{"ok":"` + big + `"}`), nil
	})

	round := func() {
		arg := ctx.ParseJSON(`{"text":"` + big + `"}`)
		defer arg.Free()

		fn := ctx.Global().GetPropertyStr("host")
		defer fn.Free()

		s := ctx.NewString(big)
		res, err := ctx.Invoke(fn, ctx.Global(), s)
		s.Free()
		require.NoError(t, err)

		_ = res.String()
		res.Free()

		_, err = arg.JSONStringify()
		require.NoError(t, err)

		obj := ctx.NewObject()
		obj.SetPropertyStr("name_"+big[:64], ctx.NewString(big))
		_, err = obj.GetOwnPropertyNames()
		require.NoError(t, err)
		obj.Free()

		v, err := ctx.Eval("round.js", qjs.Code(`"`+big+`".length`))
		require.NoError(t, err)
		v.Free()
	}

	for range 20 { // the heap settles
		round()
	}

	before := rt.Mem().Size()

	for range 200 { // a leak of the strings alone would be well over 100 MiB
		round()
	}

	grown := int64(rt.Mem().Size()) - int64(before)
	require.LessOrEqual(t, grown, int64(1<<20), "memory grew by %d bytes over 200 rounds (from %d)", grown, before)
}

// A closed Runtime must give back everything it took, wazero's own runtime
// included: a service that loads and reloads scripts makes many of them.
// Before Close closed the wazero runtime, each one left about 24 KiB.
func TestClosedRuntimesDoNotLeak(t *testing.T) {
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()

		var m runtime.MemStats
		runtime.ReadMemStats(&m)

		return m.HeapInuse
	}

	for range 5 {
		must(qjs.New()).Close()
	}

	before := heap()

	for range 100 {
		rt, err := qjs.New()
		require.NoError(t, err)
		rt.Close()
	}

	grown := int64(heap()) - int64(before)
	require.Less(t, grown, int64(512<<10), "100 closed runtimes left %d KiB", grown>>10)
}
