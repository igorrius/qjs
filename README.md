# qjs: QuickJS-NG for Go, without cgo

[![Go Reference](https://pkg.go.dev/badge/github.com/igorrius/qjs.svg)](https://pkg.go.dev/github.com/igorrius/qjs)
[![ci](https://github.com/igorrius/qjs/actions/workflows/ci.yml/badge.svg)](https://github.com/igorrius/qjs/actions/workflows/ci.yml)
[![MIT license](https://img.shields.io/badge/license-MIT-brightgreen.svg)](LICENSE)

qjs runs JavaScript in Go programs with [QuickJS-NG](https://github.com/quickjs-ng/quickjs), compiled to WebAssembly and run by [wazero](https://wazero.io/). Programs that use it need no C compiler and no cgo: the engine ships as `qjs.wasm`, embedded in the Go package.

- **Current QuickJS-NG.** The engine is QuickJS-NG **v0.18.0**. Every week a job checks for a new release, builds and tests it, and opens a PR with it.
- **A sandbox with a hard edge.** Scripts run in their own WebAssembly memory, with no file system (unless you set `Option.CWD`), network or process, and with memory, stack and time limits.
- **No leaks across the boundary.** Every string that crosses between Go and JavaScript is freed on the side that made it; a test holds that line (see [Memory](#memory)).
- **The binary is what the sources build.** `qjs.wasm` is reproducible byte for byte, and CI rebuilds it and compares on every change to it or its sources.

qjs started as a copy of [fastschema/qjs](https://github.com/fastschema/qjs) v0.0.6, with its full history, and keeps its API. It is maintained separately: the original has had no release since October 2025, embeds QuickJS-NG 0.10.1, and leaks a copy of every string that crosses the boundary. See [What changed from fastschema/qjs](#what-changed-from-fastschemaqjs).

## Installation

```bash
go get github.com/igorrius/qjs
```

```go
import "github.com/igorrius/qjs"
```

Go 1.25 or newer.

## Example Usage

### Basic Execution

```go
rt, err := qjs.New()
if err != nil {
	log.Fatal(err)
}

defer rt.Close()
ctx := rt.Context()

result, err := ctx.Eval("test.js", qjs.Code(`
	const person = {
		name: "Alice",
		age: 30,
		city: "New York"
	};

	const info = Object.keys(person).map(key =>
		key + ": " + person[key]
	).join(", ");

	// The last expression is the return value
	({ person: person, info: info });
`))
if err != nil {
	log.Fatal("Eval error:", err)
}
defer result.Free()
// Output: name: Alice, age: 30, city: New York
log.Println(result.GetPropertyStr("info").String())
// Output: Alice
log.Println(result.GetPropertyStr("person").GetPropertyStr("name").String())
// Output: 30
log.Println(result.GetPropertyStr("person").GetPropertyStr("age").Int32())
```

### Go function binding

```go
ctx.SetFunc("goFunction", func(this *qjs.This) (*qjs.Value, error) {
    return this.Context().NewString("Hello from Go!"), nil
})

result, err := ctx.Eval("test.js", qjs.Code(`
	const message = goFunction();
	message;
`))
if err != nil {
	log.Fatal("Eval error:", err)
}
defer result.Free()

// Output: Hello from Go!
log.Println(result.String())
```

### HTTP Handlers in JavaScript
```go
package main

import (
	"fmt"
	"log"
	"net/http"

	"github.com/igorrius/qjs"
)

func must[T any](val T, err error) T {
	if err != nil {
		log.Fatalf("Error: %v", err)
	}
	return val
}

const script = `
// JS handlers for HTTP routes
const about = () => {
	return "QuickJS in Go - Hello World!";
};

const contact = () => {
	return "Contact us at contact@example.com";
};

export default { about, contact };
`

func main() {
	rt := must(qjs.New())
	defer rt.Close()
	ctx := rt.Context()

	// Precompile the script to bytecode
	byteCode := must(ctx.Compile("script.js", qjs.Code(script), qjs.TypeModule()))
	// Use a pool of runtimes for concurrent requests
	pool := qjs.NewPool(3, &qjs.Option{}, func(r *qjs.Runtime) error {
		results := must(r.Context().Eval("script.js", qjs.Bytecode(byteCode), qjs.TypeModule()))
		// Store the exported functions in the global object for easy access
		r.Context().Global().SetPropertyStr("handlers", results)
		return nil
	})

	// Register HTTP handlers based on JS functions
	val := must(ctx.Eval("script.js", qjs.Bytecode(byteCode), qjs.TypeModule()))
	methodNames := must(val.GetOwnPropertyNames())
	val.Free()
	for _, methodName := range methodNames {
		http.HandleFunc("/"+methodName, func(w http.ResponseWriter, r *http.Request) {
			runtime := must(pool.Get())
			defer pool.Put(runtime)

			// Call the corresponding JS function
			handlers := runtime.Context().Global().GetPropertyStr("handlers")
			result := must(handlers.InvokeJS(methodName))
			fmt.Fprint(w, result.String())
			result.Free()
		})
	}

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hello from Go's HTTP server!")
	})

	log.Println("Server listening on :8080")
	if err := http.ListenAndServe(":8080", nil); err != nil {
		log.Fatalf("Server error: %v\n", err)
	}
}
```

### Async operations

**Awaiting a promise**

```go
// The runtime is used by one goroutine at a time (see Memory), so keep the
// call and resolve its promise later on the goroutine that uses the runtime.
var pending *qjs.This
ctx.SetAsyncFunc("asyncFunction", func(this *qjs.This) {
	pending = this
})

result, err := ctx.Eval("test.js", qjs.Code(`
async function main() {
	const result = await asyncFunction();
	return result;
}
({ main: main() });
`))

if err != nil {
	log.Fatal("Eval error:", err)
}
defer result.Free()

mainFunc := result.GetPropertyStr("main")

// Do the Go work (in another goroutine if you like), then resolve here.
pending.Promise().Resolve(ctx.NewString("Async result from Go!"))

// Wait for the promise to resolve
val, err := mainFunc.Await()
if err != nil {
	log.Fatal("Await error:", err)
}

// Output: Async result from Go!
log.Println("Awaited value:", val.String())
```

**Top level await**

```go
// asyncFunction must resolve while Eval runs: here it resolves at once
ctx.SetAsyncFunc("asyncFunction", func(this *qjs.This) {
	this.Promise().Resolve(this.Context().NewString("Async result from Go!"))
})
result, err := ctx.Eval("test.js", qjs.Code(`
	async function main() {
		const result = await asyncFunction();
		return result;
	}
	await main()
`), qjs.FlagAsync())

if err != nil {
	log.Fatal("Eval error:", err)
}

defer result.Free()
log.Println(result.String())
```

### Call JS function from Go

```go
// Call JS function from Go
result, err := ctx.Eval("test.js", qjs.Code(`
	function add(a, b) {
		return a + b;
	}

	function errorFunc() {
		throw new Error("test error");
	}

	({
		addFunc: add,
		errorFunc: errorFunc
	});
`))

if err != nil {
	log.Fatal("Eval error:", err)
}
defer result.Free()

jsAddFunc := result.GetPropertyStr("addFunc")
defer jsAddFunc.Free()

goAddFunc, err := qjs.JsFuncToGo[func(int, int) (int, error)](jsAddFunc)
if err != nil {
	log.Fatal("Func conversion error:", err)
}

total, err := goAddFunc(1, 2)
if err != nil {
	log.Fatal("Func execution error:", err)
}

// Output: 3
log.Println("Addition result:", total)

jsErrorFunc := result.GetPropertyStr("errorFunc")
defer jsErrorFunc.Free()

goErrorFunc, err := qjs.JsFuncToGo[func() (any, error)](jsErrorFunc)
if err != nil {
	log.Fatal("Func conversion error:", err)
}

_, err = goErrorFunc()
if err != nil {
	// Output:
	// JS function execution failed: Error: test error
  //  at errorFunc (test.js:7:13)
	log.Println(err.Error())
}
```

### ES Modules

```go
// Load a utility module
if _, err = ctx.Load("math-utils.js", qjs.Code(`
	export function add(a, b) {
		return a + b;
	}

	export function multiply(a, b) {
		return a * b;
	}

	export function power(base, exponent) {
		return Math.pow(base, exponent);
	}

	export const PI = 3.14159;
	export const E = 2.71828;
	export default {
		add,
		multiply,
		power,
		PI,
		E
	};
`)); err != nil {
	log.Fatal("Module load error:", err)
}

// Use the module
result, err := ctx.Eval("use-math.js", qjs.Code(`
	import mathUtils, { add, multiply, power, PI } from 'math-utils.js';

	const calculations = {
		addition: add(10, 20),
		multiplication: multiply(6, 7),
		power: power(2, 8),
		circleArea: PI * power(5, 2),
		defaultAdd: mathUtils.add(10, 20)
	};

	export default calculations;
`), qjs.TypeModule())

if err != nil {
	log.Fatal("Module eval error:", err)
}

// Output:
// Addition: 30
// Multiplication: 42
// Power: 256
// Circle Area: 78.54
// Default Add: 30
fmt.Printf("Addition: %d\n", result.GetPropertyStr("addition").Int32())
fmt.Printf("Multiplication: %.0f\n", result.GetPropertyStr("multiplication").Float64())
fmt.Printf("Power: %.0f\n", result.GetPropertyStr("power").Float64())
fmt.Printf("Circle Area: %.2f\n", result.GetPropertyStr("circleArea").Float64())
fmt.Printf("Default Add: %.d\n", result.GetPropertyStr("defaultAdd").Int32())
result.Free()
```

### Bytecode Compilation

```go
script := `
	function fibonacci(n) {
		if (n <= 1) return n;
		return fibonacci(n - 1) + fibonacci(n - 2);
	}

	function factorial(n) {
		return n <= 1 ? 1 : n * factorial(n - 1);
	}

	const result = {
		fib10: fibonacci(10),
		fact5: factorial(5),
		timestamp: Date.now()
	};

	result;
`

// Compile the script to bytecode
bytecode, err := ctx.Compile("math-functions.js", qjs.Code(script))
if err != nil {
	log.Fatal("Compilation error:", err)
}

fmt.Printf("Bytecode size: %d bytes\n", len(bytecode))

// Execute the compiled bytecode
result, err := ctx.Eval("compiled-math.js", qjs.Bytecode(bytecode))
if err != nil {
	log.Fatal("Bytecode execution error:", err)
}

fmt.Printf("Fibonacci(10): %d\n", result.GetPropertyStr("fib10").Int32())
fmt.Printf("Factorial(5): %d\n", result.GetPropertyStr("fact5").Int32())
result.Free()
```

### ProxyValue Support

ProxyValue is a feature that allows you to pass Go values directly to JavaScript without full serialization, enabling efficient sharing of complex objects, functions, and resources.

ProxyValue creates a lightweight JavaScript wrapper around Go values, storing only a reference ID rather than copying the entire value. This is particularly useful for **pass-through scenarios** where JavaScript receives a Go value and passes it back to Go without needing to access its contents.

Key benefits:
- **Zero-copy data sharing** - no serialization/deserialization overhead.
- **Pass-through efficiency** - JavaScript can hold and return Go values without conversion.
- **Type preservation** - original Go types are maintained across boundaries.
- **Resource efficiency** - perfect for objects like `context.Context`, database connections, or large structs.

#### Basic ProxyValue Usage

```go
// Create a Go function that accepts context and a number
goFuncWithContext := func(c context.Context, num int) int {
	// Access context values in Go
	log.Println("Context value:", c.Value("key"))
	return num * 2
}

// Convert Go function to JavaScript function
jsFuncWithContext, err := qjs.ToJSValue(ctx, goFuncWithContext)
if err != nil {
	log.Fatal("Func conversion error:", err)
}
defer jsFuncWithContext.Free()
ctx.Global().SetPropertyStr("funcWithContext", jsFuncWithContext)

// Create a helper function that returns a ProxyValue
ctx.SetFunc("$context", func(this *qjs.This) (*qjs.Value, error) {
	// Create context as ProxyValue - JavaScript will never access its contents
	passContext := context.WithValue(context.Background(), "key", "value123")
	val := ctx.NewProxyValue(passContext)
	return val, nil
})

// JavaScript gets context as ProxyValue and passes it to Go function
result, err := ctx.Eval("test.js", qjs.Code(`
	funcWithContext($context(), 10);
`))
if err != nil {
	log.Fatal("Eval error:", err)
}
defer result.Free()

// Output: 20
log.Println("Result:", result.Int32())
```

### GO-JS Conversion

```go
package main

import (
	"fmt"
	"log"

	"github.com/igorrius/qjs"
)

type Post struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Author User   `json:"author"`
}

type User struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Age  int    `json:"age"`
}

// Method on User struct
func (u User) GetDisplayName() string {
	return fmt.Sprintf("%s (%d)", u.Name, u.Age)
}

func (u User) IsAdult() bool {
	return u.Age >= 18
}

func main() {
	rt, err := qjs.New()
	if err != nil {
		log.Fatalf("Failed to create QuickJS runtime: %v", err)
	}
	defer rt.Close()
	ctx := rt.Context()

	ctx.Global().SetPropertyStr("goInt", ctx.NewInt32(55))
	ctx.Global().SetPropertyStr("goString", ctx.NewString("Hello, World!"))
	jsUser, err := qjs.ToJSValue(ctx, User{ID: 1, Name: "Alice", Age: 25})
	if err != nil {
		log.Fatalf("Failed to convert User to JS value: %v", err)
	}
	ctx.Global().SetPropertyStr("goUser", jsUser)

	result, err := ctx.Eval("test.js", qjs.Code(`
		const post = {
			id: goInt,
			name: goString,
			author: goUser,
			displayName: goUser.GetDisplayName(),
			isAdult: goUser.IsAdult()
		};
		post;
	`))
	if err != nil {
		log.Fatalf("Failed to evaluate JS code: %v", err)
	}
	defer result.Free()

	goPost, err := qjs.JsValueToGo[Post](result)
	if err != nil {
		log.Fatalf("Failed to convert JS value to Post: %v", err)
	}

	// Output:
	// Post ID: 55
	// Post Name: Hello, World!
	// Author ID: 1
	// Author Name: Alice
	// Author Age: 25
	// Author Display Name: Alice (25)
	// Author Is Adult: true
	log.Printf("Post ID: %d\n", goPost.ID)
	log.Printf("Post Name: %s\n", goPost.Name)
	log.Printf("Author ID: %d\n", goPost.Author.ID)
	log.Printf("Author Name: %s\n", goPost.Author.Name)
	log.Printf("Author Age: %d\n", goPost.Author.Age)
	log.Printf("Author Display Name: %s\n", goPost.Author.GetDisplayName())
	log.Printf("Author Is Adult: %t\n", goPost.Author.IsAdult())
}
```

### Pool

```go
package main

import (
	"log"
	"sync"

	"github.com/igorrius/qjs"
)

func main() {
	setupFunc := func(rt *qjs.Runtime) error {
		ctx := rt.Context()
		ctx.Eval("setup.js", qjs.Code(`
			function getMessage(workerId, taskId) {
				return "Hello from pooled runtime: " + workerId + "-" + taskId;
			}
		`))
		return nil
	}
	// Create a pool with 3 runtimes
	pool := qjs.NewPool(3, &qjs.Option{}, setupFunc)
	numWorkers := 5
	numTasks := 3
	var wg sync.WaitGroup

	for i := range numWorkers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < numTasks; j++ {
				rt, err := pool.Get()
				if err != nil {
					log.Fatalf("Failed to get runtime from pool: %v", err)
				}
				defer pool.Put(rt)
				ctx := rt.Context()
				workerIdValue := ctx.NewInt32(int32(workerID))
				taskIdValue := ctx.NewInt32(int32(j))
				ctx.Global().SetPropertyStr("workerID", workerIdValue)
				ctx.Global().SetPropertyStr("taskID", taskIdValue)

				// Use the runtime
				result, err := ctx.Eval("pool-test.js", qjs.Code(`
					({
						message: getMessage(workerID, taskID),
						timestamp: Date.now(),
					});
				`))
				if err != nil {
					log.Fatalf("JS execution error: %v", err)
				}
				defer result.Free()
				log.Println(result.GetPropertyStr("message").String())
			}
		}(i)
	}
	wg.Wait()
}
```

## Memory

A runtime's WebAssembly memory only grows, so anything left behind in it stays until the runtime is closed. The rules:

- **Values you get, you free.** Every `*Value` a call returns (`Eval`, `Invoke`, `GetPropertyStr`, `NewString`, ...) is yours: call `Free` when done.
- **Setters take ownership.** `SetProperty`, `SetPropertyStr` and `SetPropertyIndex` take the value, as QuickJS does: don't `Free` it afterwards (`Clone` it first to keep using it). `Map.Set`, `Set.Add` and `Array.Push` don't: free your value as usual.
- **A Go function owns its arguments.** Each value in `this.Args()` is a reference of its own: `Free` it when done, or hand it to something that takes ownership. The library never frees them, because a function may keep them.
- **Strings are the library's job.** Strings passed in (code, names, JSON) and read out (`String`, `JSONStringify`) are copied and freed by qjs itself.

- **Close every runtime, stopped ones too.** With `CloseOnContextDone`, a runtime whose context ends is stopped and cannot be used again; `Close` still frees it.
- **One goroutine at a time.** A `Runtime` and everything from it (contexts, values, promises) is not safe for concurrent use. Use it from one goroutine at a time, or take one runtime per goroutine from a `Pool`. Go work behind an async function can run in another goroutine, but it must not call into the runtime (`NewString`, `Promise().Resolve`, ...) while another goroutine is using it, `Await` included.

`TestStringsDoNotLeak` runs 200 rounds of 32 KiB strings through every one of these paths and fails if the memory grows by more than 1 MiB.

## QuickJS-NG updates

`qjswasm/quickjs` is a git submodule pinned to a QuickJS-NG release tag, and `qjs.wasm` is built from it and the glue code in `qjswasm/`.

- Every Monday the [update-quickjs](.github/workflows/update-quickjs.yml) workflow compares the submodule with the latest QuickJS-NG release. If there is a newer one, it builds `qjs.wasm`, runs the tests and opens a PR; if the build or the tests fail, it opens an issue instead. A person merges the PR.
- The [wasm](.github/workflows/wasm.yml) workflow rebuilds `qjs.wasm` whenever it or its sources change and fails unless the committed file is exactly what they build.
- Projects that use qjs only `go get` a new version: no C anywhere in their builds.

## Building qjs.wasm

Only needed to change the engine or the glue code. Linux x86_64 with `cmake`, `make` and `curl`:

```bash
git clone --recursive https://github.com/igorrius/qjs.git
cd qjs
make wasm   # scripts/build-wasm.sh: fetches the pinned WASI SDK and binaryen, checks their SHA-256, builds qjs.wasm
make test
```

## What changed from fastschema/qjs

- QuickJS-NG 0.10.1 → 0.18.0, with the glue code moved to its API.
- Strings returned from C (`String`, `JSONStringify`, atoms) are one block Go frees after reading: before, the C string stayed behind (and `JSONStringify` freed it before Go read it, which could garble its start).
- Strings copied into C (`NewString`, `ParseJSON`, property names, code and file names to eval) and the eval options are freed after the call: before, they stayed behind.
- `Context.NewStringHandle` returns a `*Handle` (C memory, freed with `Free`) instead of a `*Value`.
- No file system by default: `Option.CWD` is mounted only when it is set. Before, an empty `CWD` mounted the process's working directory, which scripts could read and write.
- `SetProperty` frees the atom it makes; the setters' ownership is documented.
- A second `FreeQJSRuntime` panics in Go instead of freeing the runtime twice in C.
- CI: one Linux job for tests and one for lint, instead of 16; the Docker, release and coverage jobs of the original are gone.

## License

MIT, see [LICENSE](LICENSE) and [NOTICE](NOTICE). Built on [QuickJS-NG](https://github.com/quickjs-ng/quickjs), [QuickJS](https://bellard.org/quickjs/) by Fabrice Bellard, [wazero](https://wazero.io/), and the work of [fastschema/qjs](https://github.com/fastschema/qjs).
