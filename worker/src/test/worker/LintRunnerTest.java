package worker;

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import javax.tools.JavaCompiler;
import javax.tools.ToolProvider;

class LintRunnerTest {

    void testUnusedDuplicateAndJavadocImports() throws Exception {
        Path tempDir = Files.createTempDirectory("ja-worker-lint-");
        try {
            Path sourceFile = tempDir.resolve("Main.java");
            Files.writeString(sourceFile, """
                    import java.time.Duration;
                    import java.util.HashMap;
                    import java.util.List;
                    import java.util.List;

                    /** Uses {@link Duration} in Javadoc. */
                    public class Main {
                        // HashMap in comment
                        public static void main(String[] args) {
                            List<String> items = List.of("HashMap");
                            System.out.println(items);
                        }
                    }
                    """);

            JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
            LintRunner.Result result = LintRunner.run(
                    compiler,
                    List.of("-encoding", "UTF-8", "-Xlint:all,-processing", "-proc:none"),
                    List.of("unused-import", "wildcard-import"),
                    List.of(sourceFile.toString()));

            assert result.ok() : "expected ok lint result";
            assert result.diagnostics().size() == 2 : "expected 2 diagnostics, got " + result.diagnostics();
            assert result.diagnostics().stream().anyMatch(diagnostic -> diagnostic.rule().equals("unused-import") && diagnostic.message().equals("unused import: java.util.HashMap"))
                    : result.diagnostics();
            assert result.diagnostics().stream().anyMatch(diagnostic -> diagnostic.rule().equals("unused-import") && diagnostic.message().equals("duplicate import: java.util.List"))
                    : result.diagnostics();
            assert result.diagnostics().stream().noneMatch(diagnostic -> diagnostic.message().contains("Duration"))
                    : result.diagnostics();
        } finally {
            deleteQuietly(tempDir);
        }
    }

    void testWildcardAndJavacXlintWarnings() throws Exception {
        Path tempDir = Files.createTempDirectory("ja-worker-wild-");
        try {
            Path sourceFile = tempDir.resolve("Wild.java");
            Files.writeString(sourceFile, """
                    import java.util.*;

                    public class Wild {
                        public static List raw() {
                            return List.of("a");
                        }
                    }
                    """);

            JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
            LintRunner.Result result = LintRunner.run(
                    compiler,
                    List.of("-encoding", "UTF-8", "-Xlint:all,-processing", "-proc:none"),
                    List.of("unused-import", "wildcard-import"),
                    List.of(sourceFile.toString()));

            assert result.ok() : "expected ok lint result";
            assert result.diagnostics().stream().anyMatch(diagnostic -> diagnostic.rule().equals("rawtypes")) : result.diagnostics();
            assert result.diagnostics().stream().anyMatch(diagnostic -> diagnostic.rule().equals("wildcard-import") && diagnostic.message().equals("wildcard import: java.util.*"))
                    : result.diagnostics();
        } finally {
            deleteQuietly(tempDir);
        }
    }

    private static void deleteQuietly(Path directory) throws Exception {
        try (var paths = Files.walk(directory)) {
            paths.sorted((first, second) -> second.compareTo(first)).forEach(path -> {
                try {
                    Files.deleteIfExists(path);
                } catch (Exception ignored) {
                }
            });
        }
    }
}
