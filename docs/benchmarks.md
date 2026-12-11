# Benchmarks

All numbers on this page are local measurements collected on an Apple Silicon MacBook Pro. Treat them as real-machine reference points rather than cross-platform guarantees. Every Gradle run uses a warm Gradle 9.7.1 daemon with `--configuration-cache` enabled.

## Reproducible repository benchmarks

The projects under `bench/` are included in this repository so you can run the comparison locally with `make bench`. These numbers were measured on Temurin JDK 21 and Gradle 9.7.1.

| Workload | Baseline | ja |
| --- | --- | --- |
| Single file edit and compile | 286.3 ms with javac | 16.9 ms |
| Single file cached run | 254.0 ms with java | 50.1 ms |
| Gson fat JAR edit and build | 454.1 ms thin JAR in Gradle | 36.6 ms fat JAR |
| 18-file HTTP server cached build | 530 to 631 ms in Gradle | 5 to 12 ms |
| 18-file HTTP server edit and compile | 730 to 745 ms in Gradle | 46 to 84 ms |
| Edit, compile, boot, and first HTTP 200 | 2,490 to 2,737 ms in Gradle | 166 to 220 ms |
| Daemon resident memory | 158 to 415 MiB in Gradle | 35 to 104 MiB |

Steady-state HTTP latency on the 18-file server is identical across both tools at 0.14 to 0.18 milliseconds median because both emit standard `.class` bytecode on the same OpenJDK runtime.

## Local service benchmark

These numbers come from a separate local benchmark of a small MongoDB HTTP service extracted from production. The service source is private and is not included in this repository.

Both versions expose the same HTTP endpoints, use MapStruct 1.6.3 for mapping, talk to the same local MongoDB container, and run on Temurin JDK 25.0.2 with 2 warmup runs and 5 measured runs per metric. The Gradle version runs Spring Boot 4.0.5, Lombok, JUnit 5, and ArchUnit 1.5.1. The `ja` version runs plain Java 25 constructor wiring, JDK `HttpServer` on virtual threads, the official `mongodb-driver-sync` 5.6.4 driver, `ja test`, and [ja-arch](https://github.com/xgrimauu/ja-arch).

Because the two versions also compare Spring Boot against plain Java, the startup, JAR size, and HTTP latency rows reflect both the build tool and removing the framework. The compile, cache, and test rows isolate the build and test pipeline directly.

| Metric | Gradle and Spring Boot | ja and plain Java 25 | Ratio |
| --- | --- | --- | --- |
| Clean full compile with warm daemons | 591.2 ms | 189.1 ms | 3.1x faster |
| Cached no-change build | 281.2 ms | 6.9 ms | 40.6x faster |
| Edit 1 production file and compile | 429.3 ms | 166.9 ms | 2.6x faster |
| Edit 1 file and build fat JAR | 503.4 ms | 177.0 ms | 2.8x faster |
| Fat JAR size | 25.98 MiB | 2.54 MiB | 10.2x smaller |
| Edit 1 file, boot, and first HTTP 200 | 1,176.5 ms | 307.5 ms | 3.8x faster |
| Cold fat JAR startup to first HTTP 200 | 1,047.2 ms | 149.8 ms | 7.0x faster |
| Steady-state MongoDB GET median | 2.12 ms at 407 req/s | 1.34 ms at 665 req/s | 1.6x faster |
| Daemon resident memory | 613.8 MiB | 232.0 MiB | 2.6x smaller |

## Local test and architecture rule benchmark

Measured on the same local service with 4 unit tests and 4 hexagonal architecture rules on Temurin JDK 25.0.2, using 2 warmup runs and 5 measured runs per case. Both suites scan the application classes once and cache the parsed result across all 4 architecture rules.

| Metric | Gradle, JUnit 5, and ArchUnit 1.5.1 | ja and ja-arch | Ratio |
| --- | --- | --- | --- |
| Run 4 unit tests with main cached | 571.6 ms | 39.9 ms | 14.3x faster |
| Run all 8 tests with main cached | 1,087.8 ms | 63.5 ms | 17.1x faster |
| Run only ArchitectureTest with main cached | 1,413.2 ms | 97.3 ms | 14.5x faster |
| Edit ArchitectureTest and run all 8 tests | 1,405.8 ms | 130.3 ms | 10.8x faster |
| Edit unit test and run all 8 tests | 1,330.8 ms | 116.3 ms | 11.4x faster |
| ArchitectureTest inside the JVM | 375.0 ms | 26.6 ms | 14.1x faster |
| Architecture library size | 4.46 MiB across 5 JARs | 9.8 KiB in 1 source file | 467x smaller |
