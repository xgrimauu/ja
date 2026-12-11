# ja

Java is a great language buried under twenty years of build and framework cargo cult.

Modern OpenJDK starts in tens of milliseconds, compiles hot code fast, and ships records, pattern matching, virtual threads, and a strong standard library. What slows Java down is everything stacked on top of it. Five empty folders before your first source file, imperative Groovy build scripts, half-gigabyte build daemons, and reflection containers that scan the whole classpath at boot all hide how fast plain Java already is.

`ja` is a different way to work with Java. You get the edit, compile, test, and run loop of Go or C while writing standard Java on OpenJDK.

## Quick start

Install `ja` from source with Go and JDK 17 or newer on your machine:

```sh
git clone https://github.com/xgrimauu/ja.git
cd ja
make install
```

Create a project and run it:

```sh
ja init --org com.example my-app
cd my-app
ja run
```

You can also run a single `.java` file with no manifest at all:

```sh
ja run cli/examples/Hello.java world
```

## How a project looks

Packages start directly under `src/main` and `src/test`. Your organization lives once in `ja.toml` instead of repeating `src/main/java/com/company/project/` across every folder.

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

One static manifest replaces build scripts and plugin graphs:

```toml
org = "com.example"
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

### Dependencies without magic

`ja` supports two kinds of libraries side by side:

1. Source packages in `[dependencies]` and `[test.dependencies]` can point to local folders or pinned Git tags like [ja-arch](https://github.com/xgrimauu/ja-arch). Test dependencies never enter `ja run`, `ja lint`, or production JARs.
2. Existing Maven Central libraries live in `[maven]`, with transitive POM resolution and parallel downloads so you do not have to rewrite the world on day one.

Every remote dependency is pinned by SHA-256 in `ja.lock`. `ja` also scans dependency bytecode for `java.lang.reflect` and prints the result in `ja deps` so hidden reflection becomes visible. Standard JSR-269 annotation processors like MapStruct run from `[processors]` and stay out of runtime classpaths, while Lombok is rejected explicitly.

## How it stays fast

- Native startup and hashing happen in Go. Cache keys hash sources, compiler flags, dependencies, and the JDK `release` file with SHA-256. It never spawns `javac -version`.
- Compilation and linting run inside a small persistent Java worker over a Unix domain socket, capped at 128 megabytes of heap with automatic idle shutdown. You never pay cold `javac` startup on every edit.
- Testing needs zero frameworks. `ja test` scans compiled `src/test` bytecode in Go for `void test*()` methods, writes a reflection-free test runner, caches that runner across test edits, and runs tests in a fresh `java -ea` process.
- Linting combines `javac -Xlint` warnings with Java abstract syntax tree rules written against `jdk.compiler` inside the same warm worker.
- `ja build` outputs one deterministic, self-contained executable fat JAR by default.

## Benchmarks

Measured on Apple Silicon with Temurin JDK 21 and Gradle 9.7.1 using the projects included in this repository. Run `make bench` to reproduce these numbers on your own machine.

| Workload | Baseline | ja |
| --- | --- | --- |
| Single file edit and compile | 286.3 ms with javac | 16.9 ms |
| Single file cached run | 254.0 ms with java | 50.1 ms |
| Gson fat JAR edit and build | 454.1 ms thin JAR in Gradle | 36.6 ms fat JAR |
| 18-file HTTP server cached build | 530 to 631 ms in Gradle | 5 to 12 ms |
| 18-file HTTP server edit and compile | 730 to 745 ms in Gradle | 46 to 84 ms |
| Edit, compile, boot, and first HTTP 200 | 2,490 to 2,737 ms in Gradle | 166 to 220 ms |
| Daemon resident memory | 158 to 415 MiB in Gradle | 35 to 104 MiB |

Gradle runs use the warm Gradle daemon with `--configuration-cache` enabled. Steady-state HTTP latency is identical across both tools because both emit standard `.class` bytecode on the same OpenJDK runtime.

## Commands

Manage projects and dependencies:

```sh
ja init --org com.example my-app
ja add ../my-lib
ja add --test github.com/xgrimauu/ja-arch@v0.1.0
ja add com.google.code.gson:gson:2.11.0
ja add --processor org.mapstruct:mapstruct-processor:1.6.3
ja deps
ja deps --json
ja sync
```

Run and build:

```sh
ja run
ja run --timing
ja run -- --port 8080
ja build
ja build -o app.jar
ja build -o build/classes
```

Test and lint:

```sh
ja test
ja test --filter RouterTest#testGet
ja test --json
ja test --timing
ja lint
ja lint --file src/main/Main.java
ja lint --strict
ja lint --json
```

Inspect the worker and cache:

```sh
ja daemon status
ja daemon start
ja daemon stop
ja clean
ja clean --all
ja version
```

## Ecosystem and roadmap

`ja` is the start of a smaller, reflection-free Java ecosystem built from first principles:

- [ja-arch](https://github.com/xgrimauu/ja-arch) enforces hexagonal and package architecture rules in 10 kilobytes of Java 25 source using `java.lang.classfile` with zero external JARs.
- Next on `ja` are JUnit 5 test support via `[test.maven]`, public signature hashing to skip downstream recompiles when only method bodies change, and small Git source libraries for HTTP, JSON, and SQL.

## Requirements and environment

`ja` requires JDK 17 or newer on `PATH`, `JAVA_HOME`, or `JA_JAVA_HOME`, plus Go to build from source.

- `JA_JAVA_HOME` overrides `JAVA_HOME` and `PATH` for JDK discovery.
- `JA_CACHE_DIR` overrides the cache directory.
- `JA_MAVEN_REPO` overrides the Maven repository URL. The default is Maven Central.
- `JA_DAEMON_IDLE_SECONDS` sets the worker idle timeout in seconds. The default is 300.
