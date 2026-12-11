package worker;

import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStreamReader;
import java.io.OutputStreamWriter;
import java.io.PrintWriter;
import java.io.StringWriter;
import java.net.StandardProtocolFamily;
import java.net.UnixDomainSocketAddress;
import java.nio.channels.Channels;
import java.nio.channels.ServerSocketChannel;
import java.nio.channels.SocketChannel;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Base64;
import java.util.List;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;
import javax.tools.JavaCompiler;
import javax.tools.JavaFileObject;
import javax.tools.StandardJavaFileManager;
import javax.tools.ToolProvider;

public final class JaWorker {
    private static final Object COMPILE_LOCK = new Object();
    private static final JavaCompiler COMPILER = ToolProvider.getSystemJavaCompiler();
    private static final AtomicLong LAST_ACTIVITY = new AtomicLong(System.nanoTime());
    private static final AtomicBoolean RUNNING = new AtomicBoolean(true);

    public static void main(String[] args) throws Exception {
        if (COMPILER == null) {
            System.err.println("system JavaCompiler is unavailable");
            System.exit(2);
        }

        boolean stdio = false;
        String socketPath = null;
        long idleSeconds = 300;

        for (int i = 0; i < args.length; i++) {
            switch (args[i]) {
                case "--stdio":
                    stdio = true;
                    break;
                case "--socket":
                    if (i + 1 >= args.length) {
                        throw new IllegalArgumentException("--socket requires a path");
                    }
                    socketPath = args[++i];
                    break;
                case "--idle-seconds":
                    if (i + 1 >= args.length) {
                        throw new IllegalArgumentException("--idle-seconds requires a number");
                    }
                    idleSeconds = Long.parseLong(args[++i]);
                    break;
                default:
                    throw new IllegalArgumentException("unknown argument: " + args[i]);
            }
        }

        if (stdio) {
            runStdio();
            return;
        }
        if (socketPath == null || socketPath.isEmpty()) {
            throw new IllegalArgumentException("either --stdio or --socket <path> is required");
        }
        runSocketDaemon(Path.of(socketPath), idleSeconds);
    }

    private static void runStdio() throws IOException {
        BufferedReader in = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        PrintWriter out = new PrintWriter(new OutputStreamWriter(System.out, StandardCharsets.UTF_8), true);
        String line;
        while ((line = in.readLine()) != null) {
            boolean keepRunning = handleLine(line, out);
            if (!keepRunning) {
                break;
            }
        }
    }

    private static void runSocketDaemon(Path socketPath, long idleSeconds) throws IOException {
        Path parent = socketPath.getParent();
        if (parent != null) {
            Files.createDirectories(parent);
        }
        Files.deleteIfExists(socketPath);
        ServerSocketChannel server = ServerSocketChannel.open(StandardProtocolFamily.UNIX);
        server.bind(UnixDomainSocketAddress.of(socketPath));

        Runtime.getRuntime().addShutdownHook(new Thread(() -> {
            try {
                Files.deleteIfExists(socketPath);
            } catch (IOException ignored) {
            }
        }));

        if (idleSeconds > 0) {
            long idleNanos = idleSeconds * 1_000_000_000L;
            Thread watchdog = new Thread(() -> {
                while (RUNNING.get()) {
                    try {
                        Thread.sleep(2000);
                    } catch (InterruptedException e) {
                        return;
                    }
                    if (System.nanoTime() - LAST_ACTIVITY.get() >= idleNanos) {
                        RUNNING.set(false);
                        try {
                            server.close();
                        } catch (IOException ignored) {
                        }
                        try {
                            Files.deleteIfExists(socketPath);
                        } catch (IOException ignored) {
                        }
                        System.exit(0);
                    }
                }
            }, "ja-idle-watchdog");
            watchdog.setDaemon(true);
            watchdog.start();
        }

        try {
            while (RUNNING.get()) {
                SocketChannel client;
                try {
                    client = server.accept();
                } catch (IOException e) {
                    if (!RUNNING.get()) {
                        break;
                    }
                    throw e;
                }
                Thread handler = new Thread(() -> serveClient(client, server, socketPath));
                handler.setDaemon(true);
                handler.start();
            }
        } finally {
            try {
                server.close();
            } catch (IOException ignored) {
            }
            Files.deleteIfExists(socketPath);
        }
    }

    private static void serveClient(SocketChannel client, ServerSocketChannel server, Path socketPath) {
        try (SocketChannel ch = client;
             BufferedReader in = new BufferedReader(new InputStreamReader(Channels.newInputStream(ch), StandardCharsets.UTF_8));
             PrintWriter out = new PrintWriter(new OutputStreamWriter(Channels.newOutputStream(ch), StandardCharsets.UTF_8), true)) {
            String line;
            while ((line = in.readLine()) != null) {
                LAST_ACTIVITY.set(System.nanoTime());
                boolean keepRunning = handleLine(line, out);
                if (!keepRunning) {
                    RUNNING.set(false);
                    out.flush();
                    try {
                        ch.shutdownOutput();
                    } catch (IOException ignored) {
                    }
                    try {
                        server.close();
                    } catch (IOException ignored) {
                    }
                    try {
                        Files.deleteIfExists(socketPath);
                    } catch (IOException ignored) {
                    }
                    System.exit(0);
                }
            }
        } catch (IOException ignored) {
        }
    }

    private static boolean handleLine(String line, PrintWriter out) {
        LAST_ACTIVITY.set(System.nanoTime());
        if (line.isEmpty()) {
            return true;
        }
        if ("PING".equals(line)) {
            out.println("PONG");
            return true;
        }
        if ("STOP".equals(line)) {
            out.println("BYE");
            return false;
        }
        if (line.startsWith("COMPILE ")) {
            out.println(handleCompile(line));
            return true;
        }
        if (line.startsWith("LINT ")) {
            out.println(handleLint(line));
            return true;
        }
        out.println("ERR 0 " + encode("unknown command: " + line));
        return true;
    }

    private static String handleCompile(String line) {
        long startNanos = System.nanoTime();
        String[] parts = line.split(" ");
        if (parts.length < 3) {
            return "ERR 0 " + encode("malformed COMPILE request");
        }

        int numOpts;
        try {
            numOpts = Integer.parseInt(parts[1]);
        } catch (NumberFormatException e) {
            return "ERR 0 " + encode("invalid option count");
        }
        if (numOpts < 0 || parts.length < 2 + numOpts + 1) {
            return "ERR 0 " + encode("invalid COMPILE argument count");
        }

        List<String> options = new ArrayList<>(numOpts);
        for (int i = 0; i < numOpts; i++) {
            options.add(decode(parts[2 + i]));
        }
        List<String> files = new ArrayList<>(parts.length - 2 - numOpts);
        for (int i = 2 + numOpts; i < parts.length; i++) {
            files.add(decode(parts[i]));
        }

        StringWriter writer = new StringWriter();
        boolean ok = false;
        synchronized (COMPILE_LOCK) {
            try (StandardJavaFileManager fm = COMPILER.getStandardFileManager(null, null, StandardCharsets.UTF_8)) {
                Iterable<? extends JavaFileObject> units = fm.getJavaFileObjectsFromStrings(files);
                JavaCompiler.CompilationTask task = COMPILER.getTask(writer, fm, null, options, null, units);
                ok = Boolean.TRUE.equals(task.call());
            } catch (Exception e) {
                if (writer.getBuffer().length() == 0) {
                    writer.write(e.getMessage() != null ? e.getMessage() : e.toString());
                }
            }
        }

        long elapsedMs = (System.nanoTime() - startNanos) / 1_000_000L;
        String status = ok ? "OK" : "ERR";
        return status + " " + elapsedMs + " " + encode(writer.toString());
    }

    private static String handleLint(String line) {
        long startNanos = System.nanoTime();
        String[] parts = line.split(" ");
        if (parts.length < 4) {
            return "ERR 0 " + encode("malformed LINT request");
        }

        int numOpts;
        try {
            numOpts = Integer.parseInt(parts[1]);
        } catch (NumberFormatException e) {
            return "ERR 0 " + encode("invalid lint option count");
        }
        int rulesIdx = 2 + numOpts;
        if (numOpts < 0 || rulesIdx >= parts.length) {
            return "ERR 0 " + encode("invalid LINT option count");
        }

        int numRules;
        try {
            numRules = Integer.parseInt(parts[rulesIdx]);
        } catch (NumberFormatException e) {
            return "ERR 0 " + encode("invalid lint rule count");
        }
        int filesIdx = rulesIdx + 1 + numRules;
        if (numRules < 0 || filesIdx >= parts.length) {
            return "ERR 0 " + encode("invalid LINT argument count");
        }

        List<String> options = new ArrayList<>(numOpts);
        for (int i = 0; i < numOpts; i++) {
            options.add(decode(parts[2 + i]));
        }
        List<String> rules = new ArrayList<>(numRules);
        for (int i = 0; i < numRules; i++) {
            rules.add(decode(parts[rulesIdx + 1 + i]));
        }
        List<String> files = new ArrayList<>(parts.length - filesIdx);
        for (int i = filesIdx; i < parts.length; i++) {
            files.add(decode(parts[i]));
        }

        LintRunner.Result result;
        synchronized (COMPILE_LOCK) {
            result = LintRunner.run(COMPILER, options, rules, files);
        }

        long elapsedMs = (System.nanoTime() - startNanos) / 1_000_000L;
        String status = result.ok() ? "OK" : "ERR";
        return status + " " + elapsedMs + " " + encode(LintDiagnostic.toJsonArray(result.diagnostics()));
    }

    private static String encode(String s) {
        return Base64.getEncoder().encodeToString(s.getBytes(StandardCharsets.UTF_8));
    }

    private static String decode(String s) {
        return new String(Base64.getDecoder().decode(s), StandardCharsets.UTF_8);
    }
}
