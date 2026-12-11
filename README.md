# ja

`ja` is a fast Go toolchain for compiling and running Java projects with flat `src/main` and `src/test` directories, `ja.toml` manifests, hash-pinned TOML `ja.lock` lockfiles, content-addressed caching, a persistent compiler worker, and self-contained fat JAR builds.

## Repository layout

- `Makefile` compiles `worker/` with `--release 17` into `cli/worker/ja-worker.jar`, builds `cli/ja`, runs Go and Java worker tests, and installs `~/.local/bin/ja`.
- `worker/` contains the `--release 17` Java compiler and abstract syntax tree linter worker using `JavacTask`, `Trees`, and `DocTrees`.
- `cli/` contains the Go source code, unit and integration tests, embedded `worker/ja-worker.jar`, and `examples/Hello.java`.
- `bench/` contains the pure Java 21 benchmark runner, a plain single-file fixture, Maven Central Gson comparison projects, and the 18-file micro HTTP server comparison against Gradle.

## Project layout

```text
my-app/
  ja.toml
  ja.lock
  src/
    main/
      Main.java
      http/
        Router.java
      resources/
        application.yml
    test/
      RouterTest.java
      resources/
        application.yml
```

```toml
org = "com.xavi"
name = "my-app"
java = 21
main = "Main"

[dependencies]
ja-json = "../ja-json"

[test.dependencies]
ja-arch = "github.com/xgrimauu/ja-arch@v0.1.0"

[maven]
"com.google.code.gson:gson" = "2.11.0"

[processors]
"org.mapstruct:mapstruct-processor" = "1.6.3"

[lint]
wildcard-import = "off"
unused-import = "error"
rawtypes = "warn"
```

## Build the binary

```sh
make build
make test
make install
```

`ja` requires a JDK 17 or newer installation on `PATH`, `JAVA_HOME`, or `JA_JAVA_HOME`.

## Commands

Initialize a project and manage dependencies:

```sh
ja init --org com.xavi my-app
ja add ../ja-json
ja add --test github.com/xgrimauu/ja-arch@v0.1.0
ja add com.google.code.gson:gson:2.11.0
ja add --processor org.mapstruct:mapstruct-processor:1.6.3
ja deps
ja deps --json
ja sync
```

Run the project in the current directory or pass a specific `.java` file or directory:

```sh
ja run
ja run --timing
ja run -- --flag value
ja run cli/examples/Hello.java world
```

Compile to a self-contained deterministic fat JAR or a `.class` directory:

```sh
ja build
ja build -o app.jar
ja build -o build/classes
```

Run zero-dependency `void test*()` methods discovered strictly under `src/test` with assertions enabled via `java -ea`:

```sh
ja test
ja test --filter RouterTest#testGet
ja test --json
ja test --timing
```

Lint a whole project or a single file using `javac -Xlint:all,-processing` plus source rules via the persistent compiler worker:

```sh
ja lint
ja lint --timing
ja lint --json
ja lint --strict
ja lint --file src/main/Main.java
ja lint --file src/main/Main.java --json
```

Manage the persistent compiler worker and build cache:

```sh
ja daemon status
ja daemon start
ja daemon stop
ja clean
ja clean --all
ja version
```

## Benchmarks

The benchmark suite in `bench/` is a pure Java 21 `ja` project with zero external dependencies:

```sh
ja run bench
ja run bench --single
ja run bench --gson
ja run bench --multifile
ja run bench --response-only
```

## Environment variables

- `JA_JAVA_HOME` overrides `JAVA_HOME` and `PATH` for JDK discovery.
- `JA_CACHE_DIR` overrides the cache directory location.
- `JA_MAVEN_REPO` overrides the Maven repository base URL, defaulting to Maven Central.
- `JA_DAEMON_IDLE_SECONDS` sets the compiler worker idle shutdown timeout in seconds, with a default of 300.
