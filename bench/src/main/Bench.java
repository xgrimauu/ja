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
        Path cwd = Path.of("").toAbsolutePath();
        Bench bench = new Bench(Files.isDirectory(cwd.resolve("ja-app")) ? cwd : cwd.resolve("bench"));
        Files.createDirectories(OUT);
        try {
            if (flags.contains("--response-only")) {
                bench.responseOnly();
                return;
            }
            boolean all = flags.stream().noneMatch(SUITE_FLAGS::contains);
            if (all || flags.contains("--single")) {
                bench.singleFile();
            }
            if (all || flags.contains("--gson")) {
                bench.gson();
            }
            if (all || flags.contains("--multifile")) {
                bench.multiFile();
            }
        } finally {
            Proc.runQuietly(null, JA_ENV, bench.ja, "daemon", "stop");
            deleteTree(OUT);
        }
    }

    private void singleFile() throws Exception {
        Path dir = root.resolve("single-file");
        Path hello = dir.resolve("Hello.java");
        String jaOut = OUT.resolve("single-ja").toString();
        String javacOut = OUT.resolve("single-javac").toString();
        String original = Files.readString(hello);
        try {
            resetJa();
            double[] jaCold = {ja(dir, "build", "-o", jaOut, "Hello.java")};
            double[] javacCold = {time(dir, javac, "-d", javacOut, "Hello.java")};

            Files.writeString(hello, helloSource(100));
            ja(dir, "build", "-o", jaOut, "Hello.java");

            double[] jaEdit = new double[5];
            double[] javacEdit = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(hello, helloSource(200 + i));
                jaEdit[i] = ja(dir, "build", "-o", jaOut, "Hello.java");
                javacEdit[i] = time(dir, javac, "-d", javacOut, "Hello.java");
            }

            double[] jaCached = new double[5];
            for (int i = 0; i < 5; i++) {
                jaCached[i] = ja(dir, "build", "-o", jaOut, "Hello.java");
            }

            double[] jaEditRun = new double[5];
            double[] javacJavaEditRun = new double[5];
            double[] launcherEditRun = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(hello, helloSource(400 + i));
                jaEditRun[i] = output(HELLO_OUTPUT, dir, JA_ENV, ja, "run", "Hello.java");
                javacJavaEditRun[i] = time(dir, javac, "-d", javacOut, "Hello.java")
                        + output(HELLO_OUTPUT, dir, NO_ENV, java, "-cp", javacOut, "Hello");
                launcherEditRun[i] = output(HELLO_OUTPUT, dir, NO_ENV, java, "Hello.java");
            }

            double[] jaCachedRun = new double[5];
            double[] launcherCachedRun = new double[5];
            for (int i = 0; i < 5; i++) {
                jaCachedRun[i] = output(HELLO_OUTPUT, dir, JA_ENV, ja, "run", "Hello.java");
                launcherCachedRun[i] = output(HELLO_OUTPUT, dir, NO_ENV, java, "Hello.java");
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
            Files.writeString(hello, original);
        }
    }

    private void gson() throws Exception {
        Path jaApp = root.resolve("gson-app");
        Path gradleApp = root.resolve("gradle-gson-app");
        Path jaMain = jaApp.resolve("src/main/Main.java");
        Path gradleMain = gradleApp.resolve("src/main/java/Main.java");
        String jar = OUT.resolve("gson-app.jar").toString();
        String jaOriginal = Files.readString(jaMain);
        String gradleOriginal = Files.readString(gradleMain);
        try {
            ja(jaApp, "sync");
            output(HttpBench.EXPECTED_BODY, jaApp, JA_ENV, ja, "run");
            ja(jaApp, "build", "-o", jar);
            output(HttpBench.EXPECTED_BODY, jaApp, NO_ENV, java, "-jar", jar);
            output(HttpBench.EXPECTED_BODY, gradleApp, NO_ENV, GRADLE, "run");

            resetJa();
            Files.deleteIfExists(Path.of(jar));
            resetGradle(gradleApp);
            double[] jaCold = {ja(jaApp, "build", "-o", jar)};
            double[] gradleCold = {time(gradleApp, GRADLE, "--no-configuration-cache", "jar")};

            for (int i = 0; i < 2; i++) {
                Files.writeString(jaMain, gsonSource(100 + i));
                ja(jaApp, "build", "-o", jar);
                Files.writeString(gradleMain, gsonSource(100 + i));
                time(gradleApp, GRADLE, "--configuration-cache", "jar");
            }

            double[] jaEdit = new double[5];
            double[] gradleEdit = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(jaMain, gsonSource(200 + i));
                jaEdit[i] = ja(jaApp, "build", "-o", jar);
                Files.writeString(gradleMain, gsonSource(200 + i));
                gradleEdit[i] = time(gradleApp, GRADLE, "--configuration-cache", "jar");
            }

            time(gradleApp, GRADLE, "--configuration-cache", "jar");
            double[] jaCached = new double[5];
            double[] gradleCached = new double[5];
            for (int i = 0; i < 5; i++) {
                jaCached[i] = ja(jaApp, "build", "-o", jar);
                gradleCached[i] = time(gradleApp, GRADLE, "--configuration-cache", "jar");
            }

            output(HttpBench.EXPECTED_BODY, gradleApp, NO_ENV, GRADLE, "--configuration-cache", "run");
            double[] jaEditRun = new double[3];
            double[] gradleEditRun = new double[3];
            for (int i = 0; i < 3; i++) {
                Files.writeString(jaMain, gsonSource(400 + i));
                jaEditRun[i] = output(HttpBench.EXPECTED_BODY, jaApp, JA_ENV, ja, "run");
                Files.writeString(gradleMain, gsonSource(400 + i));
                gradleEditRun[i] = output(HttpBench.EXPECTED_BODY, gradleApp, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double[] jaCachedRun = new double[3];
            double[] gradleCachedRun = new double[3];
            for (int i = 0; i < 3; i++) {
                jaCachedRun[i] = output(HttpBench.EXPECTED_BODY, jaApp, JA_ENV, ja, "run");
                gradleCachedRun[i] = output(HttpBench.EXPECTED_BODY, gradleApp, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            System.out.println("=== Suite 2: Java with Maven Central Gson (gson-app vs gradle-gson-app) ===");
            System.out.println("=== VERIFIED: {\"author\":\"Xavi Grimau\"} on ja run, java -jar fat JAR and gradle run ===\n");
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
            Files.writeString(jaMain, jaOriginal);
            Files.writeString(gradleMain, gradleOriginal);
        }
    }

    private void multiFile() throws Exception {
        Path jaApp = root.resolve("ja-app");
        Path gradleApp = root.resolve("gradle-app");
        Path jaAuthor = jaApp.resolve(AUTHOR_SERVICE);
        Path gradleAuthor = gradleApp.resolve(AUTHOR_SERVICE);
        String jar = OUT.resolve("ja-app.jar").toString();
        String jaOriginal = Files.readString(jaAuthor);
        String gradleOriginal = Files.readString(gradleAuthor);
        try {
            resetJa();
            Files.deleteIfExists(Path.of(jar));
            resetGradle(gradleApp);
            double[] jaCold = {ja(jaApp, "build", "-o", jar)};
            double[] gradleCold = {time(gradleApp, GRADLE, "--no-configuration-cache", "jar")};

            for (int i = 0; i < 3; i++) {
                Files.writeString(jaAuthor, authorSource(100 + i));
                ja(jaApp, "build", "-o", jar);
                Files.writeString(gradleAuthor, authorSource(100 + i));
                time(gradleApp, GRADLE, "--configuration-cache", "jar");
            }

            double[] jaEdit = new double[5];
            double[] gradleEdit = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(jaAuthor, authorSource(200 + i));
                jaEdit[i] = ja(jaApp, "build", "-o", jar);
                Files.writeString(gradleAuthor, authorSource(200 + i));
                gradleEdit[i] = time(gradleApp, GRADLE, "--configuration-cache", "jar");
            }

            time(gradleApp, GRADLE, "--configuration-cache", "jar");
            double[] jaCached = new double[5];
            double[] gradleCached = new double[5];
            for (int i = 0; i < 5; i++) {
                jaCached[i] = ja(jaApp, "build", "-o", jar);
                gradleCached[i] = time(gradleApp, GRADLE, "--configuration-cache", "jar");
            }

            serverGet(gradleApp, NO_ENV, GRADLE, "--configuration-cache", "run");
            double[] jaEditRun = new double[3];
            double[] gradleEditRun = new double[3];
            for (int i = 0; i < 3; i++) {
                Files.writeString(jaAuthor, authorSource(400 + i));
                jaEditRun[i] = serverGet(jaApp, JA_ENV, ja, "run");
                Files.writeString(gradleAuthor, authorSource(400 + i));
                gradleEditRun[i] = serverGet(gradleApp, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double[] jaCachedRun = new double[3];
            double[] gradleCachedRun = new double[3];
            for (int i = 0; i < 3; i++) {
                jaCachedRun[i] = serverGet(jaApp, JA_ENV, ja, "run");
                gradleCachedRun[i] = serverGet(gradleApp, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double jaRss = jaDaemonRssMb();
            double gradleRss = gradleDaemonRssMb();

            HttpBench.Latency jaLatency = latency(jaApp, JA_ENV, ja, "run");
            HttpBench.Latency gradleLatency = latency(gradleApp, NO_ENV, GRADLE, "--configuration-cache", "run");

            System.out.println("=== Suite 3: Multi-file 18-file HTTP server (ja-app vs gradle-app) ===");
            System.out.println("=== VERIFIED: GET /get returned HTTP 200 {\"author\":\"Xavi Grimau\"} on both ja and Gradle ===\n");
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
            System.out.printf("   %-30s%7.1f MB%n", "ja worker daemon:", jaRss);
            System.out.printf("   %-30s%7.1f MB%s%n", "gradle daemon:", gradleRss,
                    jaRss > 0 ? "  (%.1fx more memory)".formatted(gradleRss / jaRss) : "");
            System.out.println();
            printLatency(jaLatency, gradleLatency);
        } finally {
            Files.writeString(jaAuthor, jaOriginal);
            Files.writeString(gradleAuthor, gradleOriginal);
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

    private double ja(Path cwd, String... args) throws IOException, InterruptedException {
        return Proc.run(cwd, JA_ENV, command(ja, args)).ms();
    }

    private static double time(Path cwd, String... cmd) throws IOException, InterruptedException {
        return Proc.run(cwd, NO_ENV, cmd).ms();
    }

    private static double output(String expected, Path cwd, Map<String, String> env, String... cmd)
            throws IOException, InterruptedException {
        Proc.Result result = Proc.run(cwd, env, cmd);
        if (result.out().lines().noneMatch(expected::equals)) {
            throw new IllegalStateException("Expected output " + expected + " from " + String.join(" ", cmd)
                    + "\nSTDOUT:\n" + result.out() + "\nSTDERR:\n" + result.err());
        }
        return result.ms();
    }

    private static double serverGet(Path cwd, Map<String, String> env, String... cmd) throws IOException, InterruptedException {
        long start = System.nanoTime();
        try (Proc.Server server = Proc.Server.start(cwd, env, cmd)) {
            HttpBench.getOk(server.port());
            return (System.nanoTime() - start) / 1e6;
        }
    }

    private static HttpBench.Latency latency(Path cwd, Map<String, String> env, String... cmd)
            throws IOException, InterruptedException {
        try (Proc.Server server = Proc.Server.start(cwd, env, cmd)) {
            return HttpBench.measure(server.port(), 200, 1000);
        }
    }

    private double jaDaemonRssMb() throws IOException, InterruptedException {
        Matcher matcher = DAEMON_PID.matcher(Proc.run(null, JA_ENV, ja, "daemon", "status").out());
        return matcher.find() ? rssMb(matcher.group(1)) : 0;
    }

    private static double rssMb(String pid) throws IOException, InterruptedException {
        String rss = Proc.run(null, NO_ENV, "ps", "-o", "rss=", "-p", pid).out().strip();
        return rss.isEmpty() ? 0 : Long.parseLong(rss) / 1024.0;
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

    private static String helloSource(int rev) {
        return """
                public class Hello {
                    private static final int REV = %d;

                    public static void main(String[] args) {
                        System.out.println("hello-single-file");
                    }
                }
                """.formatted(rev);
    }

    private static String gsonSource(int rev) {
        return """
                import com.google.gson.Gson;
                import java.util.Map;

                public class Main {
                    private static final int REV = %d;

                    public static void main(String[] args) {
                        System.out.println(new Gson().toJson(Map.of("author", "Xavi Grimau")));
                    }
                }
                """.formatted(rev);
    }

    private static String authorSource(int rev) {
        return """
                package com.xavi.microserver.service;

                import com.xavi.microserver.model.AuthorProfile;

                public final class AuthorService {

                    private static final int REV = %d;
                    private static final AuthorProfile AUTHOR = new AuthorProfile("Xavi Grimau");

                    public AuthorProfile currentAuthor() {
                        return REV >= 0 ? AUTHOR : AUTHOR;
                    }
                }
                """.formatted(rev);
    }
}
