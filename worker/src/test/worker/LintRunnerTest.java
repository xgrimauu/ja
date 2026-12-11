package worker;

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import javax.tools.JavaCompiler;
import javax.tools.ToolProvider;

class LintRunnerTest {

    void testUnusedDuplicateAndJavadocImports() throws Exception {
        Path dir = Files.createTempDirectory("ja-worker-lint-");
        try {
            Path src = dir.resolve("Main.java");
            Files.writeString(src, """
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
            LintRunner.Result res = LintRunner.run(
                    compiler,
                    List.of("-encoding", "UTF-8", "-Xlint:all,-processing", "-proc:none"),
                    List.of("unused-import", "wildcard-import"),
                    List.of(src.toString()));

            assert res.ok() : "expected ok lint result";
            assert res.diagnostics().size() == 2 : "expected 2 diagnostics, got " + res.diagnostics();
            assert res.diagnostics().stream().anyMatch(d -> d.rule().equals("unused-import") && d.message().equals("unused import: java.util.HashMap"))
                    : res.diagnostics();
            assert res.diagnostics().stream().anyMatch(d -> d.rule().equals("unused-import") && d.message().equals("duplicate import: java.util.List"))
                    : res.diagnostics();
            assert res.diagnostics().stream().noneMatch(d -> d.message().contains("Duration"))
                    : res.diagnostics();
        } finally {
            deleteQuietly(dir);
        }
    }

    void testWildcardAndJavacXlintWarnings() throws Exception {
        Path dir = Files.createTempDirectory("ja-worker-wild-");
        try {
            Path src = dir.resolve("Wild.java");
            Files.writeString(src, """
                    import java.util.*;

                    public class Wild {
                        public static List raw() {
                            return List.of("a");
                        }
                    }
                    """);

            JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
            LintRunner.Result res = LintRunner.run(
                    compiler,
                    List.of("-encoding", "UTF-8", "-Xlint:all,-processing", "-proc:none"),
                    List.of("unused-import", "wildcard-import"),
                    List.of(src.toString()));

            assert res.ok() : "expected ok lint result";
            assert res.diagnostics().stream().anyMatch(d -> d.rule().equals("rawtypes")) : res.diagnostics();
            assert res.diagnostics().stream().anyMatch(d -> d.rule().equals("wildcard-import") && d.message().equals("wildcard import: java.util.*"))
                    : res.diagnostics();
        } finally {
            deleteQuietly(dir);
        }
    }

    private static void deleteQuietly(Path dir) throws Exception {
        try (var walk = Files.walk(dir)) {
            walk.sorted((a, b) -> b.compareTo(a)).forEach(p -> {
                try {
                    Files.deleteIfExists(p);
                } catch (Exception ignored) {
                }
            });
        }
    }
}
