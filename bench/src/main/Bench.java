package bench;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;
import java.util.Comparator;
import java.util.List;
import java.util.Map;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import java.util.stream.Stream;

public final class Bench {

    private static final Path JA_CACHE = Path.of("/tmp/ja-bench-java-cache");
    private static final Path OUT = Path.of("/tmp/ja-bench-java-out");
    private static final String GRADLE = Files.isExecutable(Path.of("/opt/homebrew/bin/gradle")) ? "/opt/homebrew/bin/gradle" : "gradle";
    private static final String HELLO_OUTPUT = "hello-single-file";
    private static final String AUTHOR_SERVICE = "src/main/java/com/xavi/microserver/service/AuthorService.java";
    private static final Map<String, String> JA_ENV = Map.of("JA_CACHE_DIR", JA_CACHE.toString());
    private static final Map<String, String> NO_ENV = Map.of();
    private static final List<String> SUITE_FLAGS = List.of("--single", "--gson", "--multifile");
    private static final Pattern DAEMON_PID = Pattern.compile("pid=(\\d+)");

    private final Path root;
    private final String ja;
    private final String javac;
    private final String java;

    private Bench(Path root) {
        this.root = root;
        Path localJa = root.resolve("../cli/ja").normalize();
        this.ja = (Files.isExecutable(localJa) ? localJa : Path.of(System.getProperty("user.home"), ".local/bin/ja")).toString();
        this.javac = jdkTool("javac");
        this.java = jdkTool("java");
    }

    public static void main(String[] args) throws Exception {
        List<String> flags = List.of(args);
        for (String flag : flags) {
            if (!SUITE_FLAGS.contains(flag) && !flag.equals("--response-only")) {
                System.err.println("usage: ja run -- [--single] [--gson] [--multifile] [--response-only]");
                System.exit(2);
            }
        }
        Path workingDir = Path.of("").toAbsolutePath();
        Bench bench = new Bench(Files.isDirectory(workingDir.resolve("ja-app")) ? workingDir : workingDir.resolve("bench"));
        Files.createDirectories(OUT);
        try {
            if (flags.contains("--response-only")) {
                bench.responseOnly();
                return;
            }
            boolean runAllSuites = flags.stream().noneMatch(SUITE_FLAGS::contains);
            if (runAllSuites || flags.contains("--single")) {
                bench.singleFile();
            }
            if (runAllSuites || flags.contains("--gson")) {
                bench.gson();
            }
            if (runAllSuites || flags.contains("--multifile")) {
                bench.multiFile();
            }
        } finally {
            Proc.runQuietly(null, JA_ENV, bench.ja, "daemon", "stop");
            deleteTree(OUT);
        }
    }

    private void singleFile() throws Exception {
        Path suiteDir = root.resolve("single-file");
        Path helloFile = suiteDir.resolve("Hello.java");
        String jaOutputDir = OUT.resolve("single-ja").toString();
        String javacOutputDir = OUT.resolve("single-javac").toString();
        String originalSource = Files.readString(helloFile);
        try {
            resetJa();
            double[] jaCold = {ja(suiteDir, "build", "-o", jaOutputDir, "Hello.java")};
            double[] javacCold = {time(suiteDir, javac, "-d", javacOutputDir, "Hello.java")};

            Files.writeString(helloFile, helloSource(100));
            ja(suiteDir, "build", "-o", jaOutputDir, "Hello.java");

            double[] jaEdit = new double[5];
            double[] javacEdit = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(helloFile, helloSource(200 + i));
                jaEdit[i] = ja(suiteDir, "build", "-o", jaOutputDir, "Hello.java");
                javacEdit[i] = time(suiteDir, javac, "-d", javacOutputDir, "Hello.java");
            }

            double[] jaCached = new double[5];
            for (int i = 0; i < 5; i++) {
                jaCached[i] = ja(suiteDir, "build", "-o", jaOutputDir, "Hello.java");
            }

            double[] jaEditRun = new double[5];
            double[] javacJavaEditRun = new double[5];
            double[] launcherEditRun = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(helloFile, helloSource(400 + i));
                jaEditRun[i] = output(HELLO_OUTPUT, suiteDir, JA_ENV, ja, "run", "Hello.java");
                javacJavaEditRun[i] = time(suiteDir, javac, "-d", javacOutputDir, "Hello.java")
                        + output(HELLO_OUTPUT, suiteDir, NO_ENV, java, "-cp", javacOutputDir, "Hello");
                launcherEditRun[i] = output(HELLO_OUTPUT, suiteDir, NO_ENV, java, "Hello.java");
            }

            double[] jaCachedRun = new double[5];
            double[] launcherCachedRun = new double[5];
            for (int i = 0; i < 5; i++) {
                jaCachedRun[i] = output(HELLO_OUTPUT, suiteDir, JA_ENV, ja, "run", "Hello.java");
                launcherCachedRun[i] = output(HELLO_OUTPUT, suiteDir, NO_ENV, java, "Hello.java");
            }

            System.out.println("=== Suite 1: Plain single Java file (single-file/Hello.java) ===\n");
            System.out.println("1. Cold build (no daemon, empty cache):");
            row("ja build", jaCold);
            row("javac", javacCold, jaCold);
            System.out.println("\n2. Warm edited build (edit Hello.java, median of 5):");
            row("ja build (worker daemon)", jaEdit);
            row("javac", javacEdit, jaEdit);
            System.out.println("\n3. Cached build (no changes, median of 5):");
            row("ja build", jaCached);
            System.out.println("\n4. Warm edited run (edit Hello.java, median of 5):");
            row("ja run", jaEditRun);
            row("javac + java", javacJavaEditRun, jaEditRun);
            row("java Hello.java", launcherEditRun, jaEditRun);
            System.out.println("\n5. Cached run (no changes, median of 5):");
            row("ja run", jaCachedRun);
            row("java Hello.java", launcherCachedRun, jaCachedRun);
            System.out.println();
        } finally {
            Files.writeString(helloFile, originalSource);
        }
    }

    private void gson() throws Exception {
        Path jaAppDir = root.resolve("gson-app");
        Path gradleAppDir = root.resolve("gradle-gson-app");
        Path jaMainFile = jaAppDir.resolve("src/main/Main.java");
        Path gradleMainFile = gradleAppDir.resolve("src/main/java/Main.java");
        String jarPath = OUT.resolve("gson-app.jar").toString();
        String jaOriginal = Files.readString(jaMainFile);
        String gradleOriginal = Files.readString(gradleMainFile);
        try {
            ja(jaAppDir, "sync");
            output(HttpBench.EXPECTED_BODY, jaAppDir, JA_ENV, ja, "run");
            ja(jaAppDir, "build", "-o", jarPath);
            output(HttpBench.EXPECTED_BODY, jaAppDir, NO_ENV, java, "-jar", jarPath);
            output(HttpBench.EXPECTED_BODY, gradleAppDir, NO_ENV, GRADLE, "run");

            resetJa();
            Files.deleteIfExists(Path.of(jarPath));
            resetGradle(gradleAppDir);
            double[] jaCold = {ja(jaAppDir, "build", "-o", jarPath)};
            double[] gradleCold = {time(gradleAppDir, GRADLE, "--no-configuration-cache", "jar")};

            for (int i = 0; i < 2; i++) {
                Files.writeString(jaMainFile, gsonSource(100 + i));
                ja(jaAppDir, "build", "-o", jarPath);
                Files.writeString(gradleMainFile, gsonSource(100 + i));
                time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
            }

            double[] jaEdit = new double[5];
            double[] gradleEdit = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(jaMainFile, gsonSource(200 + i));
                jaEdit[i] = ja(jaAppDir, "build", "-o", jarPath);
                Files.writeString(gradleMainFile, gsonSource(200 + i));
                gradleEdit[i] = time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
            }

            time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
            double[] jaCached = new double[5];
            double[] gradleCached = new double[5];
            for (int i = 0; i < 5; i++) {
                jaCached[i] = ja(jaAppDir, "build", "-o", jarPath);
                gradleCached[i] = time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
            }

            output(HttpBench.EXPECTED_BODY, gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            double[] jaEditRun = new double[3];
            double[] gradleEditRun = new double[3];
            for (int i = 0; i < 3; i++) {
                Files.writeString(jaMainFile, gsonSource(400 + i));
                jaEditRun[i] = output(HttpBench.EXPECTED_BODY, jaAppDir, JA_ENV, ja, "run");
                Files.writeString(gradleMainFile, gsonSource(400 + i));
                gradleEditRun[i] = output(HttpBench.EXPECTED_BODY, gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double[] jaCachedRun = new double[3];
            double[] gradleCachedRun = new double[3];
            for (int i = 0; i < 3; i++) {
                jaCachedRun[i] = output(HttpBench.EXPECTED_BODY, jaAppDir, JA_ENV, ja, "run");
                gradleCachedRun[i] = output(HttpBench.EXPECTED_BODY, gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            System.out.println("=== Suite 2: Java with Maven Central Gson (gson-app vs gradle-gson-app) ===");
            System.out.println("=== VERIFIED: {\"author\":\"John Doe\"} on ja run, java -jar fat JAR and gradle run ===\n");
            System.out.println("1. Cold build (no daemon, empty build cache):");
            row("ja build (fat JAR)", jaCold);
            row("gradle jar", gradleCold, jaCold);
            System.out.println("\n2. Warm edited build (edit Main.java, median of 5):");
            row("ja build (fat JAR)", jaEdit);
            row("gradle jar (config cache)", gradleEdit, jaEdit);
            System.out.println("\n3. Cached build (no changes, median of 5):");
            row("ja build (fat JAR)", jaCached);
            row("gradle jar (config cache)", gradleCached, jaCached);
            System.out.println("\n4. Warm edited run (edit Main.java, median of 3):");
            row("ja run", jaEditRun);
            row("gradle run (config cache)", gradleEditRun, jaEditRun);
            System.out.println("\n5. Cached run (no changes, median of 3):");
            row("ja run", jaCachedRun);
            row("gradle run (config cache)", gradleCachedRun, jaCachedRun);
            System.out.println();
        } finally {
            Files.writeString(jaMainFile, jaOriginal);
            Files.writeString(gradleMainFile, gradleOriginal);
        }
    }

    private void multiFile() throws Exception {
        Path jaAppDir = root.resolve("ja-app");
        Path gradleAppDir = root.resolve("gradle-app");
        Path jaAuthorFile = jaAppDir.resolve(AUTHOR_SERVICE);
        Path gradleAuthorFile = gradleAppDir.resolve(AUTHOR_SERVICE);
        String jarPath = OUT.resolve("ja-app.jar").toString();
        String jaOriginal = Files.readString(jaAuthorFile);
        String gradleOriginal = Files.readString(gradleAuthorFile);
        try {
            resetJa();
            Files.deleteIfExists(Path.of(jarPath));
            resetGradle(gradleAppDir);
            double[] jaCold = {ja(jaAppDir, "build", "-o", jarPath)};
            double[] gradleCold = {time(gradleAppDir, GRADLE, "--no-configuration-cache", "jar")};

            for (int i = 0; i < 3; i++) {
                Files.writeString(jaAuthorFile, authorSource(100 + i));
                ja(jaAppDir, "build", "-o", jarPath);
                Files.writeString(gradleAuthorFile, authorSource(100 + i));
                time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
            }

            double[] jaEdit = new double[5];
            double[] gradleEdit = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(jaAuthorFile, authorSource(200 + i));
                jaEdit[i] = ja(jaAppDir, "build", "-o", jarPath);
                Files.writeString(gradleAuthorFile, authorSource(200 + i));
                gradleEdit[i] = time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
            }

            time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
            double[] jaCached = new double[5];
            double[] gradleCached = new double[5];
            for (int i = 0; i < 5; i++) {
                jaCached[i] = ja(jaAppDir, "build", "-o", jarPath);
                gradleCached[i] = time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
            }

            serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            double[] jaEditRun = new double[3];
            double[] gradleEditRun = new double[3];
            for (int i = 0; i < 3; i++) {
                Files.writeString(jaAuthorFile, authorSource(400 + i));
                jaEditRun[i] = serverGet(jaAppDir, JA_ENV, ja, "run");
                Files.writeString(gradleAuthorFile, authorSource(400 + i));
                gradleEditRun[i] = serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double[] jaCachedRun = new double[3];
            double[] gradleCachedRun = new double[3];
            for (int i = 0; i < 3; i++) {
                jaCachedRun[i] = serverGet(jaAppDir, JA_ENV, ja, "run");
                gradleCachedRun[i] = serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double jaRssMb = jaDaemonRssMb();
            double gradleRssMb = gradleDaemonRssMb();

            HttpBench.Latency jaLatency = latency(jaAppDir, JA_ENV, ja, "run");
            HttpBench.Latency gradleLatency = latency(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");

            System.out.println("=== Suite 3: Multi-file 18-file HTTP server (ja-app vs gradle-app) ===");
            System.out.println("=== VERIFIED: GET /get returned HTTP 200 {\"author\":\"John Doe\"} on both ja and Gradle ===\n");
            System.out.println("1. Cold build (no daemon, empty build cache):");
            row("ja build (fat JAR)", jaCold);
            row("gradle jar", gradleCold, jaCold);
            System.out.println("\n2. Warm edited build (edit AuthorService.java, median of 5):");
            row("ja build (fat JAR)", jaEdit);
            row("gradle jar (config cache)", gradleEdit, jaEdit);
            System.out.println("\n3. Cached build (no changes, median of 5):");
            row("ja build (fat JAR)", jaCached);
            row("gradle jar (config cache)", gradleCached, jaCached);
            System.out.println("\n4. Edit 1 file -> compile + start HTTP server + GET /get 200 (median of 3):");
            row("ja run", jaEditRun);
            row("gradle run (config cache)", gradleEditRun, jaEditRun);
            System.out.println("\n5. Unchanged -> start HTTP server + GET /get 200 (median of 3):");
            row("ja run", jaCachedRun);
            row("gradle run (config cache)", gradleCachedRun, jaCachedRun);
            System.out.println("\n6. Resident daemon memory (RSS):");
            System.out.printf("   %-30s%7.1f MB%n", "ja worker daemon:", jaRssMb);
            System.out.printf("   %-30s%7.1f MB%s%n", "gradle daemon:", gradleRssMb,
                    jaRssMb > 0 ? "  (%.1fx more memory)".formatted(gradleRssMb / jaRssMb) : "");
            System.out.println();
            printLatency(jaLatency, gradleLatency);
        } finally {
            Files.writeString(jaAuthorFile, jaOriginal);
            Files.writeString(gradleAuthorFile, gradleOriginal);
        }
    }

    private void responseOnly() throws Exception {
        HttpBench.Latency jaLatency = latency(root.resolve("ja-app"), JA_ENV, ja, "run");
        HttpBench.Latency gradleLatency = latency(root.resolve("gradle-app"), NO_ENV, GRADLE, "--configuration-cache", "run");
        printLatency(jaLatency, gradleLatency);
    }

    private static void printLatency(HttpBench.Latency jaLatency, HttpBench.Latency gradleLatency) {
        System.out.println("7. HTTP GET /get response time (first request + 200 warmup + 1000 measured keep-alive requests):");
        System.out.printf("   %-30s%s%n", "ja run:", jaLatency.format());
        System.out.printf("   %-30s%s%n", "gradle run:", gradleLatency.format());
    }

    private double ja(Path workingDir, String... args) throws IOException, InterruptedException {
        return Proc.run(workingDir, JA_ENV, command(ja, args)).ms();
    }

    private static double time(Path workingDir, String... command) throws IOException, InterruptedException {
        return Proc.run(workingDir, NO_ENV, command).ms();
    }

    private static double output(String expected, Path workingDir, Map<String, String> environment, String... command)
            throws IOException, InterruptedException {
        Proc.Result result = Proc.run(workingDir, environment, command);
        if (result.out().lines().noneMatch(expected::equals)) {
            throw new IllegalStateException("Expected output " + expected + " from " + String.join(" ", command)
                    + "\nSTDOUT:\n" + result.out() + "\nSTDERR:\n" + result.err());
        }
        return result.ms();
    }

    private static double serverGet(Path workingDir, Map<String, String> environment, String... command) throws IOException, InterruptedException {
        long startNanos = System.nanoTime();
        try (Proc.Server server = Proc.Server.start(workingDir, environment, command)) {
            HttpBench.getOk(server.port());
            return (System.nanoTime() - startNanos) / 1e6;
        }
    }

    private static HttpBench.Latency latency(Path workingDir, Map<String, String> environment, String... command)
            throws IOException, InterruptedException {
        try (Proc.Server server = Proc.Server.start(workingDir, environment, command)) {
            return HttpBench.measure(server.port(), 200, 1000);
        }
    }

    private double jaDaemonRssMb() throws IOException, InterruptedException {
        Matcher matcher = DAEMON_PID.matcher(Proc.run(null, JA_ENV, ja, "daemon", "status").out());
        return matcher.find() ? rssMb(matcher.group(1)) : 0;
    }

    private static double rssMb(String pid) throws IOException, InterruptedException {
        String rssKilobytes = Proc.run(null, NO_ENV, "ps", "-o", "rss=", "-p", pid).out().strip();
        return rssKilobytes.isEmpty() ? 0 : Long.parseLong(rssKilobytes) / 1024.0;
    }

    private static double gradleDaemonRssMb() throws IOException, InterruptedException {
        return Proc.run(null, NO_ENV, "ps", "-eo", "pid=,rss=,command=").out().lines()
                .filter(line -> line.contains("GradleDaemon"))
                .map(line -> line.strip().split("\\s+", 3))
                .mapToDouble(parts -> Long.parseLong(parts[1]) / 1024.0)
                .max()
                .orElse(0);
    }

    private void resetJa() throws IOException, InterruptedException {
        Proc.runQuietly(null, JA_ENV, ja, "daemon", "stop");
        if (!Files.isDirectory(JA_CACHE)) {
            return;
        }
        // Keep downloaded Maven JARs so cold builds measure compilation, not network.
        try (Stream<Path> entries = Files.list(JA_CACHE)) {
            for (Path entry : entries.filter(entry -> !entry.getFileName().toString().equals("deps")).toList()) {
                deleteTree(entry);
            }
        }
    }

    private static void resetGradle(Path project) throws IOException, InterruptedException {
        Proc.runQuietly(project, NO_ENV, GRADLE, "--stop");
        deleteTree(project.resolve("build"));
        deleteTree(project.resolve(".gradle"));
    }

    private static void deleteTree(Path path) throws IOException {
        if (!Files.exists(path, LinkOption.NOFOLLOW_LINKS)) {
            return;
        }
        try (Stream<Path> walk = Files.walk(path)) {
            for (Path entry : walk.sorted(Comparator.reverseOrder()).toList()) {
                Files.delete(entry);
            }
        }
    }

    private static void row(String label, double[] samples) {
        System.out.printf("   %-30s%s%n", label + ":", Stats.summary(samples));
    }

    private static void row(String label, double[] samples, double[] jaSamples) {
        System.out.printf("   %-30s%s  %s%n", label + ":", Stats.summary(samples), Stats.versus(samples, jaSamples));
    }

    private static String[] command(String program, String... args) {
        String[] command = new String[args.length + 1];
        command[0] = program;
        System.arraycopy(args, 0, command, 1, args.length);
        return command;
    }

    private static String jdkTool(String name) {
        String javaHome = System.getenv("JAVA_HOME");
        if (javaHome != null && !javaHome.isBlank()) {
            Path tool = Path.of(javaHome, "bin", name);
            if (Files.isExecutable(tool)) {
                return tool.toString();
            }
        }
        return name;
    }

    private static String helloSource(int revision) {
        return """
                public class Hello {
                    private static final int REV = %d;

                    public static void main(String[] args) {
                        System.out.println("hello-single-file");
                    }
                }
                """.formatted(revision);
    }

    private static String gsonSource(int revision) {
        return """
                import com.google.gson.Gson;
                import java.util.Map;

                public class Main {
                    private static final int REV = %d;

                    public static void main(String[] args) {
                        System.out.println(new Gson().toJson(Map.of("author", "John Doe")));
                    }
                }
                """.formatted(revision);
    }

    private static String authorSource(int revision) {
        return """
                package com.xavi.microserver.service;

                import com.xavi.microserver.model.AuthorProfile;

                public final class AuthorService {

                    private static final int REV = %d;
                    private static final AuthorProfile AUTHOR = new AuthorProfile("John Doe");

                    public AuthorProfile currentAuthor() {
                        return REV >= 0 ? AUTHOR : AUTHOR;
                    }
                }
                """.formatted(revision);
    }
}
