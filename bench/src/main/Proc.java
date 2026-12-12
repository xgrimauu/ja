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

    static Result run(Path workingDir, Map<String, String> environment, String... command) throws IOException, InterruptedException {
        Path stdoutFile = Files.createTempFile("ja-bench-out", ".txt");
        Path stderrFile = Files.createTempFile("ja-bench-err", ".txt");
        try {
            ProcessBuilder builder = builder(workingDir, environment, command)
                    .redirectOutput(stdoutFile.toFile())
                    .redirectError(stderrFile.toFile());
            long startNanos = System.nanoTime();
            int exitCode = builder.start().waitFor();
            double elapsedMs = (System.nanoTime() - startNanos) / 1e6;
            String stdout = Files.readString(stdoutFile);
            String stderr = Files.readString(stderrFile);
            if (exitCode != 0) {
                throw new IllegalStateException("Command failed (" + exitCode + "): " + String.join(" ", command)
                        + "\nSTDOUT:\n" + stdout + "\nSTDERR:\n" + stderr);
            }
            return new Result(elapsedMs, stdout, stderr);
        } finally {
            Files.deleteIfExists(stdoutFile);
            Files.deleteIfExists(stderrFile);
        }
    }

    static void runQuietly(Path workingDir, Map<String, String> environment, String... command) throws IOException, InterruptedException {
        builder(workingDir, environment, command).redirectOutput(Redirect.DISCARD).redirectError(Redirect.DISCARD).start().waitFor();
    }

    private static ProcessBuilder builder(Path workingDir, Map<String, String> environment, String... command) {
        ProcessBuilder builder = new ProcessBuilder(command);
        if (workingDir != null) {
            builder.directory(workingDir.toFile());
        }
        builder.environment().putAll(environment);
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

        static Server start(Path workingDir, Map<String, String> environment, String... command) throws IOException, InterruptedException {
            ProcessBuilder builder = builder(workingDir, environment, command);
            builder.environment().put("PORT", "0");
            Server server = new Server(builder.start());
            boolean listening = false;
            try {
                server.awaitPort(command);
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

        private void awaitPort(String... command) throws IOException, InterruptedException {
            drain(new BufferedReader(new InputStreamReader(process.getErrorStream(), StandardCharsets.UTF_8)), stderr);
            BufferedReader stdoutReader = new BufferedReader(new InputStreamReader(process.getInputStream(), StandardCharsets.UTF_8));
            StringBuilder capturedStdout = new StringBuilder();
            for (String line; (line = stdoutReader.readLine()) != null; ) {
                capturedStdout.append(line).append('\n');
                Matcher matcher = LISTENING.matcher(line);
                if (matcher.find()) {
                    int boundPort = Integer.parseInt(matcher.group(1));
                    if (boundPort == RESERVED_PORT) {
                        throw new IllegalStateException("Server bound reserved port " + RESERVED_PORT);
                    }
                    port = boundPort;
                    drain(stdoutReader, null);
                    return;
                }
            }
            process.waitFor(1, TimeUnit.SECONDS);
            throw new IllegalStateException("Server exited before listening: " + String.join(" ", command)
                    + "\nSTDOUT:\n" + capturedStdout + "\nSTDERR:\n" + stderr);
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
            } catch (InterruptedException interrupted) {
                Thread.currentThread().interrupt();
            }
        }

        private void stop() throws IOException, InterruptedException {
            List<ProcessHandle> descendants = process.descendants().toList();
            descendants.forEach(ProcessHandle::destroy);
            process.destroy();
            if (!process.waitFor(5, TimeUnit.SECONDS)) {
                descendants.forEach(ProcessHandle::destroyForcibly);
                process.destroyForcibly().waitFor(5, TimeUnit.SECONDS);
            }
            // GradleDaemon starts JavaExec outside the CLI process tree, so stop the listener on our ephemeral port.
            if (port > 0) {
                killListener(port);
            }
        }

        private static void killListener(int port) throws IOException, InterruptedException {
            Process lsofProcess = new ProcessBuilder("lsof", "-tiTCP:" + port, "-sTCP:LISTEN")
                    .redirectError(Redirect.DISCARD)
                    .start();
            String pidOutput = new String(lsofProcess.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
            lsofProcess.waitFor();
            pidOutput.lines()
                    .map(String::strip)
                    .filter(pid -> !pid.isEmpty())
                    .mapToLong(Long::parseLong)
                    .forEach(pid -> ProcessHandle.of(pid).ifPresent(ProcessHandle::destroy));
        }
    }
}
