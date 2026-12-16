package qjs

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	wsp1 "github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

//go:embed qjs.wasm
var wasmBytes []byte

// The runtime config holds the compilation cache, so every runtime made from it
// shares one copy of the engine's native code.
var (
	cachedRuntimeConfig wazero.RuntimeConfig
	cachedBytesHash     uint64
	compilationMutex    sync.Mutex
)

// Runtime wraps a QuickJS WebAssembly runtime with memory management.
type Runtime struct {
	wrt      wazero.Runtime
	module   api.Module
	malloc   api.Function
	free     api.Function
	mem      *Mem
	option   Option
	handle   *Handle
	context  *Context
	registry *ProxyRegistry
}

// newWazeroRuntime returns a new wazero runtime and the QuickJS module compiled in it.
//
// A wazero.CompiledModule belongs to the runtime that compiled it: function type
// IDs are numbered per runtime, and since 1.12 wazero checks imports by them. So
// each runtime compiles the module itself. Only the first one generates native
// code, the others take it from the shared compilation cache.
func newWazeroRuntime(option Option) (wazero.Runtime, wazero.CompiledModule, error) {
	qjsBytes := option.QuickJSWasmBytes
	if len(qjsBytes) == 0 {
		qjsBytes = wasmBytes
	}

	currentHash := hashBytes(qjsBytes)

	compilationMutex.Lock()

	if cachedRuntimeConfig != nil && cachedBytesHash == currentHash && !option.DisableBuildCache {
		// The option is of this runtime, not of the one that filled the cache. The
		// cache keeps the native code of both variants apart.
		config := cachedRuntimeConfig.WithCloseOnContextDone(option.CloseOnContextDone)
		compilationMutex.Unlock()

		return compileQJSModule(option.Context, config, qjsBytes)
	}

	// Hold the lock while the native code is generated, so that runtimes created
	// meanwhile wait for it instead of generating their own.
	defer compilationMutex.Unlock()

	cache := wazero.NewCompilationCache()

	if option.CacheDir != "" {
		var err error
		if cache, err = wazero.NewCompilationCacheWithDir(option.CacheDir); err != nil {
			return nil, nil, fmt.Errorf("failed to create compilation cache with dir %s: %w", option.CacheDir, err)
		}
	}

	config := wazero.
		NewRuntimeConfig().
		WithCompilationCache(cache).
		WithCloseOnContextDone(option.CloseOnContextDone)

	wrt, module, err := compileQJSModule(option.Context, config, qjsBytes)
	if err != nil {
		return nil, nil, err
	}

	cachedRuntimeConfig = config
	cachedBytesHash = currentHash

	return wrt, module, nil
}

func compileQJSModule(
	ctx context.Context,
	config wazero.RuntimeConfig,
	qjsBytes []byte,
) (wazero.Runtime, wazero.CompiledModule, error) {
	wrt := wazero.NewRuntimeWithConfig(ctx, config)

	module, err := wrt.CompileModule(ctx, qjsBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to compile qjs module: %w", err)
	}

	return wrt, module, nil
}

// New creates a QuickJS runtime with optional configuration.
func New(options ...Option) (runtime *Runtime, err error) {
	defer func() {
		rerr := AnyToError(recover())
		if rerr != nil {
			runtime = nil
			err = fmt.Errorf("failed to create QJS runtime: %w", rerr)
		}
	}()

	proxyRegistry := NewProxyRegistry()

	option, err := getRuntimeOption(proxyRegistry, options...)
	if err != nil {
		return nil, fmt.Errorf("failed to get runtime options: %w", err)
	}

	wrt, compiledModule, err := newWazeroRuntime(option)
	if err != nil {
		return nil, fmt.Errorf("failed to create global compiled module: %w", err)
	}

	// A runtime that fails to start (error or panic) must not keep its
	// wazero runtime.
	started := false
	defer func() {
		if !started {
			_ = wrt.Close(context.Background())
		}
	}()

	runtime = &Runtime{
		wrt:      wrt,
		option:   option,
		context:  &Context{Context: option.Context},
		registry: proxyRegistry,
	}

	if _, err := wsp1.Instantiate(option.Context, runtime.wrt); err != nil {
		return nil, fmt.Errorf("failed to instantiate WASI: %w", err)
	}

	if _, err := runtime.wrt.NewHostModuleBuilder("env").
		NewFunctionBuilder().
		WithFunc(option.ProxyFunction).
		Export("jsFunctionProxy").
		Instantiate(option.Context); err != nil {
		return nil, fmt.Errorf("failed to setup host module: %w", err)
	}

	fsConfig := wazero.
		NewFSConfig().
		WithDirMount(runtime.option.CWD, "/")
	if runtime.module, err = runtime.wrt.InstantiateModule(
		option.Context,
		compiledModule,
		wazero.NewModuleConfig().
			WithStartFunctions(option.StartFunctionName).
			WithSysWalltime().
			WithSysNanotime().
			WithSysNanosleep().
			WithFSConfig(fsConfig).
			WithStdout(option.Stdout).
			WithStderr(option.Stderr),
	); err != nil {
		return nil, fmt.Errorf("failed to instantiate module: %w", err)
	}

	runtime.initializeRuntime()

	started = true

	return runtime, nil
}

func (r *Runtime) Raw() uint64 {
	return r.handle.raw
}

// FreeQJSRuntime frees the QJS runtime.
func (r *Runtime) FreeQJSRuntime() {
	if r.handle == nil || r.handle.IsFreed() {
		panic(errors.New("failed to free QJS runtime: already freed"))
	}

	defer func() {
		err := AnyToError(recover())
		if err != nil {
			panic(fmt.Errorf("failed to free QJS runtime: %w", err))
		}
	}()

	r.Call("QJS_Free", r.handle.raw)
	r.handle.markFreed()
}

// Mem returns the WebAssembly memory interface for this runtime.
func (r *Runtime) Mem() *Mem {
	return r.mem
}

// String returns a string representation of the runtime.
func (r *Runtime) String() string {
	return fmt.Sprintf("QJSRuntime: %p", r)
}

// Close cleanly shuts down the runtime and frees all associated resources. It is
// safe to call on a runtime that its context stopped, and more than once.
func (r *Runtime) Close() {
	if r == nil {
		return
	}

	// Free QJS runtime handle
	if r.handle != nil && !r.handle.IsFreed() {
		r.freeEngine()
		r.handle = nil
	}

	// Close WASM module
	if r.module != nil {
		r.module.Close(r.context)
		r.module = nil
	}

	// Clear references
	if r.context != nil {
		r.context = nil
	}

	if r.registry != nil {
		r.registry.Clear()
		r.registry = nil
	}

	// Close the wazero runtime: its host modules and this runtime's
	// compiled copy of qjs.wasm live there.
	if r.wrt != nil {
		_ = r.wrt.Close(context.Background())
		r.wrt = nil
	}

	// Clear function references
	r.malloc = nil
	r.free = nil
	r.mem = nil
}

// Load executes a JavaScript file in the runtime's context.
func (r *Runtime) Load(file string, flags ...EvalOptionFunc) (*Value, error) {
	return r.context.Load(file, flags...)
}

// Eval executes JavaScript code in the runtime's context.
func (r *Runtime) Eval(file string, flags ...EvalOptionFunc) (*Value, error) {
	return r.context.Eval(file, flags...)
}

// Compile compiles JavaScript code to bytecode without executing it.
func (r *Runtime) Compile(file string, flags ...EvalOptionFunc) ([]byte, error) {
	return r.context.Compile(file, flags...)
}

// Context returns the JavaScript execution context for this runtime.
func (r *Runtime) Context() *Context {
	return r.context
}

// Call invokes a WebAssembly function by name with the given arguments.
func (r *Runtime) Call(name string, args ...uint64) *Handle {
	return NewHandle(r, r.call(name, args...))
}

// CallUnPack calls a WebAssembly function and unpacks the returned pointer.
func (r *Runtime) CallUnPack(name string, args ...uint64) (uint32, uint32) {
	return r.mem.UnpackPtr(r.Call(name, args...).raw)
}

// Malloc allocates memory in the WebAssembly linear memory and return a pointer to it.
func (r *Runtime) Malloc(size uint64) uint64 {
	ptrs, err := r.malloc.Call(r.context, size)
	if err != nil {
		panic(fmt.Errorf("failed to allocate memory: %w", err))
	}

	return ptrs[0]
}

// FreeHandle releases memory allocated in WebAssembly linear memory.
func (r *Runtime) FreeHandle(ptr uint64) {
	if _, err := r.free.Call(r.context, ptr); err != nil {
		panic(fmt.Errorf("failed to free memory: %w", err))
	}
}

// FreeJsValue frees a JavaScript value in the QuickJS runtime.
func (r *Runtime) FreeJsValue(val uint64) {
	r.Call("QJS_FreeValue", r.context.Raw(), val)
}

// NewBytesHandle creates a handle for byte data in WebAssembly memory.
func (r *Runtime) NewBytesHandle(b []byte) *Handle {
	if len(b) == 0 {
		return nil
	}

	ptr := r.Malloc(uint64(len(b)))
	r.mem.MustWrite(uint32(ptr), b)

	return NewHandle(r, ptr)
}

// NewStringHandle creates a handle for string data with null termination.
func (r *Runtime) NewStringHandle(v string) *Handle {
	// Allocate len+1 for null terminator
	ptr := r.Malloc(uint64(len(v) + 1))

	// Write string data
	r.mem.MustWrite(uint32(ptr), []byte(v))
	// Add null terminator
	r.mem.MustWrite(uint32(ptr)+uint32(len(v)), []byte{0})

	return NewHandle(r, ptr)
}

// freeEngine frees the QJS runtime for Close. Nothing can be called in a runtime
// its context stopped, at any moment until the call returns; its heap then goes
// with the WebAssembly memory. Any other failure panics.
func (r *Runtime) freeEngine() {
	defer func() {
		if p := recover(); p != nil && !r.stopped() {
			panic(p)
		}
	}()

	r.FreeQJSRuntime()
}

// stopped reports whether the runtime's context has ended and, with
// CloseOnContextDone, taken the module with it.
func (r *Runtime) stopped() bool {
	return r.module.IsClosed() || r.option.Context.Err() != nil
}

// initializeRuntime sets up the runtime components after module instantiation.
func (r *Runtime) initializeRuntime() {
	r.malloc = r.module.ExportedFunction("malloc")
	r.free = r.module.ExportedFunction("free")
	r.mem = &Mem{mem: r.module.Memory()}
	r.handle = r.Call(
		"New_QJS",
		uint64(r.option.MemoryLimit),
		uint64(r.option.MaxStackSize),
		uint64(r.option.MaxExecutionTime),
		uint64(r.option.GCThreshold),
	)

	r.context.handle = r.Call("QJS_GetContext", r.handle.raw)
	r.context.runtime = r
}

func (r *Runtime) call(name string, args ...uint64) uint64 {
	fn := r.module.ExportedFunction(name)
	if fn == nil {
		panic(fmt.Errorf("WASM function %s not found", name))
	}

	results, err := fn.Call(r.context, args...)
	if err != nil {
		stack := debug.Stack()
		panic(fmt.Errorf("failed to call %s: %w\nstack: %s", name, err, stack))
	}

	if len(results) == 0 {
		return 0
	}

	return results[0]
}

// Pool manages a collection of reusable QuickJS runtimes.
type Pool struct {
	pools      chan *Runtime
	size       int
	option     Option
	setupFuncs []func(*Runtime) error
	mu         sync.Mutex
}

// NewPool creates a new runtime pool with the specified size and configuration.
func NewPool(size int, option Option, setupFuncs ...func(*Runtime) error) *Pool {
	if size <= 0 {
		panic("pool size must be greater than 0")
	}

	p := &Pool{
		pools:      make(chan *Runtime, size),
		size:       size,
		option:     option,
		setupFuncs: setupFuncs,
	}

	return p
}

// Get returns a runtime from the pool or creates a new one if the pool is empty.
// The caller must call Put() to return the runtime when finished.
func (p *Pool) Get() (*Runtime, error) {
	if p == nil {
		return nil, errors.New("pool is nil")
	}

	// Try to get from pool first
	select {
	case rt := <-p.pools:
		return p.prepareRuntimeForUse(rt), nil
	// Pool is empty, need to create new runtime
	default:
	}

	// Double-check with lock to avoid race conditions
	p.mu.Lock()
	defer p.mu.Unlock()

	select {
	case rt := <-p.pools:
		return p.prepareRuntimeForUse(rt), nil
	default:
		return p.createNewRuntime()
	}
}

// Put returns the runtime back to the pool for reuse.
// If the pool is full, the runtime is closed to prevent resource leaks.
func (p *Pool) Put(rt *Runtime) {
	if rt == nil {
		return
	}

	// Update stack top before returning to pool
	if rt.handle != nil {
		rt.Call("QJS_UpdateStackTop", rt.handle.raw)
	}

	select {
	case p.pools <- rt:
		// Successfully returned to pool
	default:
		// Pool is full, close the runtime
		rt.Close()
	}
}

// prepareRuntimeForUse prepares a pooled runtime for use.
func (p *Pool) prepareRuntimeForUse(rt *Runtime) *Runtime {
	if rt != nil && rt.handle != nil {
		rt.Call("QJS_UpdateStackTop", rt.handle.raw)
	}

	return rt
}

// createNewRuntime creates a new runtime with setup functions applied.
func (p *Pool) createNewRuntime() (*Runtime, error) {
	rt, err := New(p.option)
	if err != nil {
		return nil, fmt.Errorf("failed to create new runtime: %w", err)
	}

	// Apply setup functions
	for i, setupFunc := range p.setupFuncs {
		err := setupFunc(rt)
		if err != nil {
			rt.Close()

			return nil, fmt.Errorf("setup function %d failed: %w", i, err)
		}
	}

	return rt, nil
}
