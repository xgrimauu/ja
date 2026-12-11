package bench;

import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStreamReader;
import java.lang.ProcessBuilder.Redirect;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.Map;
import java.util.concurrent.TimeUnit;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

final class Proc {

    record Result(double ms, String out, String err) {}

    private Proc() {}

    static Result run(Path cwd, Map<String, String> env, String... cmd) throws IOException, InterruptedException {
        Path out = Files.createTempFile("ja-bench-out", ".txt");
        Path err = Files.createTempFile("ja-bench-err", ".txt");
        try {
            ProcessBuilder builder = builder(cwd, env, cmd)
                    .redirectOutput(out.toFile())
                    .redirectError(err.toFile());
            long start = System.nanoTime();
            int code = builder.start().waitFor();
            double ms = (System.nanoTime() - start) / 1e6;
            String stdout = Files.readString(out);
            String stderr = Files.readString(err);
            if (code != 0) {
                throw new IllegalStateException("Command failed (" + code + "): " + String.join(" ", cmd)
                        + "\nSTDOUT:\n" + stdout + "\nSTDERR:\n" + stderr);
            }
            return new Result(ms, stdout, stderr);
        } finally {
            Files.deleteIfExists(out);
            Files.deleteIfExists(err);
        }
    }

    static void runQuietly(Path cwd, Map<String, String> env, String... cmd) throws IOException, InterruptedException {
        builder(cwd, env, cmd).redirectOutput(Redirect.DISCARD).redirectError(Redirect.DISCARD).start().waitFor();
    }

    private static ProcessBuilder builder(Path cwd, Map<String, String> env, String... cmd) {
        ProcessBuilder builder = new ProcessBuilder(cmd);
        if (cwd != null) {
            builder.directory(cwd.toFile());
        }
        builder.environment().putAll(env);
        return builder;
    }

    static final class Server implements AutoCloseable {

        private static final Pattern LISTENING = Pattern.compile("Listening on http://127\\.0\\.0\\.1:(\\d+)");
        private static final int RESERVED_PORT = 8090;
        private static final int MAX_CAPTURED_CHARS = 8192;

        private final Process process;
        private final StringBuffer stderr = new StringBuffer();
        private int port;

        private Server(Process process) {
            this.process = process;
        }

        static Server start(Path cwd, Map<String, String> env, String... cmd) throws IOException, InterruptedException {
            ProcessBuilder builder = builder(cwd, env, cmd);
            builder.environment().put("PORT", "0");
            Server server = new Server(builder.start());
            boolean listening = false;
            try {
                server.awaitPort(cmd);
                listening = true;
                return server;
            } finally {
                if (!listening) {
                    server.close();
                }
            }
        }

        int port() {
            return port;
        }

        private void awaitPort(String... cmd) throws IOException, InterruptedException {
            drain(new BufferedReader(new InputStreamReader(process.getErrorStream(), StandardCharsets.UTF_8)), stderr);
            BufferedReader stdout = new BufferedReader(new InputStreamReader(process.getInputStream(), StandardCharsets.UTF_8));
            StringBuilder seen = new StringBuilder();
            for (String line; (line = stdout.readLine()) != null; ) {
                seen.append(line).append('\n');
                Matcher matcher = LISTENING.matcher(line);
                if (matcher.find()) {
                    int bound = Integer.parseInt(matcher.group(1));
                    if (bound == RESERVED_PORT) {
                        throw new IllegalStateException("Server bound reserved port " + RESERVED_PORT);
                    }
                    port = bound;
                    drain(stdout, null);
                    return;
                }
            }
            process.waitFor(1, TimeUnit.SECONDS);
            throw new IllegalStateException("Server exited before listening: " + String.join(" ", cmd)
                    + "\nSTDOUT:\n" + seen + "\nSTDERR:\n" + stderr);
        }

        private static void drain(BufferedReader reader, StringBuffer sink) {
            Thread.ofPlatform().daemon().start(() -> {
                try {
                    for (String line; (line = reader.readLine()) != null; ) {
                        if (sink != null && sink.length() < MAX_CAPTURED_CHARS) {
                            sink.append(line).append('\n');
                        }
                    }
                } catch (IOException ignored) {
                    // Stream closes when the server process is killed.
                }
            });
        }

        @Override
        public void close() throws IOException {
            try {
                stop();
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
        }

        private void stop() throws IOException, InterruptedException {
            List<ProcessHandle> tree = process.descendants().toList();
            tree.forEach(ProcessHandle::destroy);
            process.destroy();
            if (!process.waitFor(5, TimeUnit.SECONDS)) {
                tree.forEach(ProcessHandle::destroyForcibly);
                process.destroyForcibly().waitFor(5, TimeUnit.SECONDS);
            }
            // GradleDaemon starts JavaExec outside the CLI process tree, so stop the listener on our ephemeral port.
            if (port > 0) {
                killListener(port);
            }
        }

        private static void killListener(int port) throws IOException, InterruptedException {
            Process lsof = new ProcessBuilder("lsof", "-tiTCP:" + port, "-sTCP:LISTEN")
                    .redirectError(Redirect.DISCARD)
                    .start();
            String pids = new String(lsof.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
            lsof.waitFor();
            pids.lines()
                    .map(String::strip)
                    .filter(pid -> !pid.isEmpty())
                    .mapToLong(Long::parseLong)
                    .forEach(pid -> ProcessHandle.of(pid).ifPresent(ProcessHandle::destroy));
        }
    }
}
