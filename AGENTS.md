# ja

## Context and goal

`ja` is a fast, opinionated Java toolchain built from scratch for the agentic era. It gives Java the edit, compile, and run speed of Go or C while keeping Java's language semantics and the OpenJDK runtime.

Most delay in Java projects comes from Gradle and Maven, imperative Groovy or Kotlin build scripts, deep transitive dependency trees, reflection frameworks that scan classpaths at startup, and multi-gigabyte build daemons. Plain Java bytecode on OpenJDK starts in tens of milliseconds and provides virtual threads, ZGC, just-in-time optimization, and `java.base`.

The long-term goal is a minimal Java toolchain paired with a clean, reflection-free Java ecosystem built incrementally.

## Design principles

- Build an opinionated toolchain like `go` and `cargo`, not a programmable task runner like Gradle. Favor fixed conventions and static declarative `ja.toml` manifests over imperative build scripts.
- Drop the Java folder cargo cult. Put production sources in `src/main` and test sources in `src/test`, with packages starting directly under `src/main` and `src/test` and `org` stored in `ja.toml`. Never require `src/main/java/com/org/project/` directory nesting.
- Target standard OpenJDK `.class` bytecode instead of writing a custom runtime or garbage collector.
- Keep Go strictly for jobs where native startup or byte throughput matters, including 1 to 5 millisecond command-line startup, SHA-256 caching, lockfiles, parallel downloads, Unix socket communication, and fat JAR zipping. Write Java language analysis such as abstract syntax tree lint rules and test runners in Java inside the persistent worker when ready, because compiled Java bytecode in a warm daemon has near-zero runtime penalty versus Go and direct access to `jdk.compiler`.
- Keep production Java code and future standard libraries free of runtime reflection, classpath scanning, and runtime bytecode proxies. Reflection does not break `ja` or slow down `javac`, so reflective Maven libraries remain usable on OpenJDK and are audited visibly through `uses_reflection` in `ja.lock` and `ja deps`. Avoiding reflection in production is a startup, simplicity, and GraalVM Native Image preference.
- Keep the compiler loaded in the small embedded `JaWorker` daemon over Unix domain sockets with a 128-megabyte heap cap and idle shutdown. Never force a cold `javac` startup on every edit, and fall back to direct `javac` when sockets are restricted.
- Inspect `.class` bytecode in Go through `cli/classfile.go` for main-class detection, reflection auditing, test class discovery, and future public-signature hashing.
- Make outputs atomic and deterministic. Hash inputs with SHA-256, pin remote dependencies in TOML `ja.lock`, commit cache directories by atomic rename, write self-contained deterministic fat JARs by default, keep source directories free of `.class` files, and forward termination signals so child processes never linger.
- Keep `cli/` lean. Allow only well-maintained, zero-transitive-dependency Go packages such as `github.com/pelletier/go-toml/v2` when replacing a full format parser, and avoid single-implementation interfaces or `Abstract*`, `*Handler`, `*Strategy`, and `*Factory` layers.
- Measure every build-pipeline claim against Gradle using the pure Java benchmark suite in `bench/` run via `ja run bench`. Never parallelize build benchmark loops with virtual threads, because `JaWorker` locks compilation, Gradle locks project directories, and overlapping suites create processor and disk contention. Use virtual threads in `bench/` only for concurrent HTTP load testing against one running server at a time after pre-warming `HttpClient`.

## Settled decisions

- Toolchain language is Go because it compiles in under a second for fast agent edit-test loops, gives 1 to 5 millisecond binary startup, keeps concurrency concise, and handles graph data structures without Rust arena indexing code.
- Config format is `ja.toml` plus a machine-generated TOML `ja.lock` lockfile parsed with `github.com/pelletier/go-toml/v2`. `ja add` edits `ja.toml` with line-level section updates to preserve user `#` comments. Local folder dependencies are hashed directly from their `.java` files on each build.
- Lint rules are configured in a `[lint]` map inside `ja.toml` using `"off"`, `"warn"`, or `"error"`, or an inline table such as `{ level = "warn" }`. Enabled rules fail `ja lint` with exit code 1 by default unless set to `"warn"`, and `--strict` treats `"warn"` as blocking.
- Dependency model is hybrid. Go-like source packages in `[dependencies]` support local folders, local JARs, and Git repositories at pinned tags or commits using Minimal Version Selection. Maven Central JARs live in a separate `[maven]` table with transitive POM resolution, parallel downloads, and bytecode `java.lang.reflect` auditing.
- Standard JSR-269 annotation processors live in a separate `[processors]` table in `ja.toml` and `[[processors]]` in `ja.lock`. When `[processors]` is empty, `ja` passes `-proc:none` to `javac`. When `[processors]` is non-empty, `ja` passes `-proc:full`, `-processorpath`, and `-s` and keeps processor JARs out of runtime `-cp` and production fat JARs. `org.projectlombok:lombok` is rejected explicitly.
- `ja build` produces a single self-contained executable fat JAR by default, copying raw compressed dependency entries through `zip.Writer.Copy`, emitting ZIP directory entries for package and resource scanning, merging `META-INF/services/*`, `META-INF/spring/*.imports`, `META-INF/spring.factories`, `META-INF/spring/aot.factories`, `META-INF/spring.handlers`, `META-INF/spring.schemas`, `META-INF/spring.tooling`, and `META-INF/spring/*.replacements`, setting `Multi-Release: true` when `META-INF/versions/` entries exist, and stripping JAR signature files and `META-INF/INDEX.LIST`.
- `src/main/resources` and `src/test/resources` are never compiled as Java sources. `ja run` puts `src/main/resources` on the runtime classpath, `ja test` puts `src/test/resources` ahead of `src/main/resources`, and `ja build` includes `src/main/resources` in fat JARs and output directories without invalidating the `.class` cache on resource edits.
- `javac` runs with `-parameters` by default so Spring MVC, Spring Data, and Jackson can read method parameter names.
- Maven POM resolution supports `<packaging>pom</packaging>` aggregate artifacts by traversing their transitive dependencies without attempting to download a `.jar` for the POM-only coordinate, loads imported BOMs in parallel, sends `User-Agent: ja/<version>`, retries HTTP 429 and transient 5xx responses, and caches JARs by coordinate.
- `ja` will not implement binary compatibility with Gradle's `org.gradle.api.Plugin` Java API. Any future plugin model must use isolated, stateless task runners with typed inputs and declared output directories.
- Never run `javac -version` on the normal execution path. Fingerprint the JDK in under a millisecond by reading the JDK `release` file in `cli/jdk.go`.
- `ja run` defaults to `.` when given no path and forwards flags after `--` to `main`. `ja build` defaults to `.`.

## Testing design

- `ja test` discovers and compiles tests ONLY from `src/test`, never treating `src/main` classes as tests.
- Two-stage cached compile compiles `src/main` through the normal build cache, then compiles `src/test` against `<mainClasses>`, main dependencies, and annotation processors through `JaWorker`.
- Execute tests in a fresh `java -ea` process for clean static state and thread isolation on every run.
- Stage 1 is implemented for zero-dependency plain Java `test*()` methods plus `[test.dependencies]` via `ja add --test <path|repo@ref>` and `[[test_git]]` in `ja.lock`, keeping test-only local and Git libraries strictly out of `ja run`, `ja lint`, and production fat JARs. `cli/classfile.go` inspects compiled `src/test` `.class` files in Go to discover non-private `void test*()` methods, generates a reflection-free `__JaTestRunner` with per-package `__JaTestBridge` helpers for package-private access without loading `java.util.Formatter`, caches runner bytecode across test-body edits and filter changes, prints compact pass, fail, and timing lines, and supports `--filter`, `--json`, `--jvm-arg`, and `--timing`.
- Stage 2 will add JUnit 5 support via `[test.maven]` in `ja.toml` and `[[test_maven]]` in `ja.lock` so test Maven dependencies never enter production builds or fat JARs. `cli/classfile.go` will scan only `<testClassesDir>` for JUnit annotations to eliminate JUnit classpath scanning, and invoke a small embedded `LauncherFactory` runner with the same compact output, `--filter`, and `--json`.

## Repository map

- `Makefile` builds the precompiled `--release 17` Java worker JAR into `cli/worker/ja-worker.jar`, builds `cli/ja`, runs Go and Java worker tests via `make test`, installs `~/.local/bin/ja`, and runs benchmarks.
- `worker/` is a flat `--release 17` `ja` project containing `worker/src/main/worker/{JaWorker,LintRunner,LintDiagnostic,LintRule,UnusedImportRule,WildcardImportRule}.java` and `worker/src/test/worker/LintRunnerTest.java`. It runs `JavaCompiler` compilation and `JavacTask` plus `Trees` and `DocTrees` abstract syntax tree linting over Unix domain sockets or `--stdio`.
- `cli/` contains the Go module `ja` at version 0.3.0, the embedded precompiled `cli/worker/ja-worker.jar`, tests, `cli/examples/Hello.java`, and the compiled binary `cli/ja`.
- `cli/main.go` parses `run`, `build`, `test`, `lint`, `init`, `add`, `sync`, `deps`, `daemon`, `clean`, and `version`, wires standard input and output, forwards `SIGINT` and `SIGTERM`, executes `java`, and packages deterministic fat JARs.
- `cli/test_cmd.go` implements `ja test` with two-stage cached compilation of `src/main` and `src/test`, bytecode test discovery strictly in `src/test`, reflection-free generated runner caching, `-ea` execution, `--filter`, `--json`, and `--timing`.
- `cli/lint.go` delegates linting to `JaWorker` over Unix sockets or one-shot `--stdio`, applies `ja.toml` `[lint]` levels, filters `--file` findings, and formats plain or `--json` output.
- `cli/manifest.go` reads and writes `ja.toml` and TOML `ja.lock` with `github.com/pelletier/go-toml/v2`, preserves comments on `ja add`, rejects unknown manifest keys, and computes remote dependency hashes so unchanged manifests skip resolution.
- `cli/deps.go` resolves and compiles local source folders, local JARs, Git source repositories, Maven runtime dependencies, and separate JSR-269 annotation processors with Minimal Version Selection, cycle detection, and SHA-256 verification.
- `cli/maven.go` parses Maven Central POM XML files, parent POM chains, properties, `<dependencyManagement>`, BOM imports, and exclusions, and downloads JARs in parallel.
- `cli/jdk.go` resolves `JA_JAVA_HOME`, `JAVA_HOME`, or `PATH` and reads the JDK `release` file.
- `cli/compiler.go` discovers single `.java` files, `src/main` trees, or `src/test` trees, checks the cache, invokes `JaWorker` or direct `javac` with classpaths and processor flags, inspects emitted classes, and commits cache entries.
- `cli/cache.go` computes the SHA-256 build key across sources, compiler flags, JDK fingerprint, classpath tokens, and processor tokens, and commits cache entries atomically.
- `cli/daemon.go` extracts embedded `cli/worker/ja-worker.jar` into the cache and manages the persistent `worker.JaWorker` process over a Unix domain socket with base64 single-line framing and a 5-minute idle exit timer.
- `cli/classfile.go` parses JVM `.class` bytecode in Go to detect main classes, discover `void test*()` methods, and audit `java/lang/reflect/` usage across JARs and compiled directories.
- `bench/` is a flat `ja` project with `bench/ja.toml` and `bench/src/main/{Bench,Proc,Stats,HttpBench}.java`. It benchmarks three targets: `bench/single-file/Hello.java`, `bench/gson-app` versus `bench/gradle-gson-app` with Maven Central Gson, and `bench/ja-app` versus `bench/gradle-app` for the 18-file HTTP server on `127.0.0.1:8090` by default or `PORT` if set.

## Measured baseline

Measured on macOS Apple Silicon with Temurin JDK 21 and Gradle 9.7.1 against the projects in `bench/`:

- Plain single file warm edited build takes 16.9 milliseconds in `ja` versus 286.3 milliseconds in `javac`, and cached `ja run` takes 50.1 milliseconds versus 254.0 milliseconds for `java Hello.java`.
- Maven Central Gson warm fat JAR build takes 36.6 milliseconds in `ja` versus 454.1 milliseconds for a thin JAR in Gradle with configuration cache.
- Multi-file 18-file HTTP server warm edited build takes 46.3 to 83.8 milliseconds in `ja` versus 729.7 to 745.1 milliseconds in Gradle with configuration cache, and cached build takes 5.4 to 12.3 milliseconds versus 529.8 to 630.5 milliseconds.
- Editing 1 file, compiling the 18-file server, starting it, and returning HTTP 200 on `GET /get` takes 166.1 to 219.7 milliseconds in `ja` versus 2490.0 to 2736.6 milliseconds in Gradle with configuration cache.
- Resident daemon memory is 35 to 104 megabytes for the `ja` compiler worker versus 158 to 415 megabytes for the Gradle daemon.
- Steady-state HTTP response latency on `GET /get` matches across both tools at roughly 0.14 to 0.18 milliseconds median because both produce identical `.class` bytecode on the same OpenJDK runtime.
- Live Maven Central MapStruct 1.6.3 annotation processing verified generating `AuthorMapperImpl.class` with 39.2-millisecond cached `ja run`, 1.3-millisecond cached fat JAR build, and `mapstruct-processor` excluded from the fat JAR.
- `ja test` cached run executes in 50.9 milliseconds total on a fresh `java -ea` JVM, and editing only a test method body hits cache on both `src/main` and the generated test runner while recompiling `src/test` in about 17 milliseconds.

## Working rules and commands

- Clean up any `JaWorker` daemon started in Go tests through `t.Cleanup` so `go test` leaves no background processes.
- Keep `bench/ja-app/src` and `bench/gradle-app/src` identical whenever modifying the benchmark app.
- `~/.local/bin/ja` symlinks to `cli/ja`, so rebuilding `cli/ja` updates `ja` on `PATH`.

```sh
make build
make test
make install
make bench
ja run bench --single
ja run bench --gson
ja run bench --multifile
ja run bench --response-only
```

## Planned stages

1. Add Stage 2 JUnit 5 support to `ja test` via `[test.maven]`, `[test.dependencies]`, `[[test_maven]]` in `ja.lock`, annotation scanning in `cli/classfile.go`, and a small `LauncherFactory` runner.
2. Extend `cli/classfile.go` to hash public class signatures so downstream modules skip recompilation when only method bodies change.
3. Build small, explicit, reflection-free Java libraries for HTTP, JSON, SQL, and logging published as Git source packages.
4. Add optional `ja build --native` integration for GraalVM Native Image on reflection-free projects.
