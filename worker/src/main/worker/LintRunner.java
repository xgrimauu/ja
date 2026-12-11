package worker;

import com.sun.source.tree.CompilationUnitTree;
import com.sun.source.util.DocTrees;
import com.sun.source.util.JavacTask;
import com.sun.source.util.Trees;

import java.io.IOException;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Set;
import javax.tools.Diagnostic;
import javax.tools.DiagnosticCollector;
import javax.tools.JavaCompiler;
import javax.tools.JavaFileObject;
import javax.tools.StandardJavaFileManager;

public final class LintRunner {
    private static final List<LintRule> ALL_RULES = List.of(
            new UnusedImportRule(),
            new WildcardImportRule());

    public record Result(boolean ok, List<LintDiagnostic> diagnostics) {
    }

    private LintRunner() {
    }

    public static Result run(
            JavaCompiler compiler,
            List<String> options,
            List<String> enabledRules,
            List<String> files) {
        DiagnosticCollector<JavaFileObject> collector = new DiagnosticCollector<>();
        List<LintDiagnostic> out = new ArrayList<>();
        boolean compileError = false;

        try (StandardJavaFileManager fm = compiler.getStandardFileManager(collector, Locale.ROOT, StandardCharsets.UTF_8)) {
            Iterable<? extends JavaFileObject> units = fm.getJavaFileObjectsFromStrings(files);
            JavaCompiler.CompilationTask rawTask = compiler.getTask(null, fm, collector, options, null, units);
            JavacTask task = (JavacTask) rawTask;

            Iterable<? extends CompilationUnitTree> parsed = task.parse();
            boolean hasParseErrors = hasErrors(collector);
            if (!hasParseErrors) {
                task.analyze();
            }

            compileError = hasErrors(collector);
            for (Diagnostic<? extends JavaFileObject> d : collector.getDiagnostics()) {
                LintDiagnostic converted = convertDiagnostic(d);
                if (converted != null) {
                    out.add(converted);
                }
            }

            if (!hasParseErrors && !enabledRules.isEmpty()) {
                List<LintRule> active = selectRules(enabledRules);
                if (!active.isEmpty()) {
                    Trees trees = Trees.instance(task);
                    DocTrees docTrees = DocTrees.instance(task);
                    for (CompilationUnitTree unit : parsed) {
                        String filePath = resolveSourcePath(unit.getSourceFile());
                        for (LintRule rule : active) {
                            rule.check(unit, filePath, trees, docTrees, out);
                        }
                    }
                }
            }
        } catch (IOException | RuntimeException e) {
            compileError = true;
            String msg = e.getMessage() != null && !e.getMessage().isBlank() ? e.getMessage() : e.toString();
            out.add(new LintDiagnostic("", 0, 0, "error", "compile", msg));
        }

        return new Result(!compileError, out);
    }

    private static List<LintRule> selectRules(List<String> enabledNames) {
        Set<String> wanted = new HashSet<>(enabledNames);
        List<LintRule> active = new ArrayList<>();
        for (LintRule rule : ALL_RULES) {
            if (wanted.contains(rule.name())) {
                active.add(rule);
            }
        }
        return active;
    }

    private static boolean hasErrors(DiagnosticCollector<JavaFileObject> collector) {
        for (Diagnostic<? extends JavaFileObject> d : collector.getDiagnostics()) {
            if (d.getKind() == Diagnostic.Kind.ERROR) {
                return true;
            }
        }
        return false;
    }

    private static LintDiagnostic convertDiagnostic(Diagnostic<? extends JavaFileObject> d) {
        String severity;
        if (d.getKind() == Diagnostic.Kind.ERROR) {
            severity = "error";
        } else if (d.getKind() == Diagnostic.Kind.WARNING || d.getKind() == Diagnostic.Kind.MANDATORY_WARNING) {
            severity = "warning";
        } else {
            return null;
        }

        String filePath = resolveSourcePath(d.getSource());
        int line = d.getLineNumber() > 0 ? (int) d.getLineNumber() : 0;
        int col = d.getColumnNumber() > 0 ? (int) d.getColumnNumber() : 0;

        String rawMsg = d.getMessage(Locale.ROOT);
        if (rawMsg == null) {
            rawMsg = "";
        }
        int newline = rawMsg.indexOf('\n');
        String firstLine = (newline >= 0 ? rawMsg.substring(0, newline) : rawMsg).trim();

        String rule;
        if ("error".equals(severity)) {
            rule = "compile";
        } else {
            rule = extractWarningCategory(d.toString(), firstLine);
        }

        String bracketPrefix = "[" + rule + "] ";
        if (firstLine.startsWith(bracketPrefix)) {
            firstLine = firstLine.substring(bracketPrefix.length()).trim();
        }

        return new LintDiagnostic(filePath, line, col, severity, rule, firstLine);
    }

    private static String extractWarningCategory(String formatted, String messageFirstLine) {
        String fromMessage = parseBracketRule(messageFirstLine);
        if (fromMessage != null) {
            return fromMessage;
        }
        if (formatted != null) {
            int warnIdx = formatted.indexOf("warning:");
            if (warnIdx >= 0) {
                String rest = formatted.substring(warnIdx + "warning:".length()).trim();
                String fromFormatted = parseBracketRule(rest);
                if (fromFormatted != null) {
                    return fromFormatted;
                }
            }
        }
        return "javac";
    }

    private static String parseBracketRule(String text) {
        if (text == null || !text.startsWith("[")) {
            return null;
        }
        int close = text.indexOf(']');
        if (close <= 1) {
            return null;
        }
        String candidate = text.substring(1, close).trim();
        for (int i = 0; i < candidate.length(); i++) {
            char c = candidate.charAt(i);
            if (!Character.isLetterOrDigit(c) && c != '-' && c != '_') {
                return null;
            }
        }
        return candidate;
    }

    private static String resolveSourcePath(JavaFileObject source) {
        if (source == null) {
            return "";
        }
        try {
            URI uri = source.toUri();
            if (uri != null && "file".equalsIgnoreCase(uri.getScheme())) {
                return Path.of(uri).toAbsolutePath().normalize().toString();
            }
        } catch (RuntimeException ignored) {
            // Fall back to source.getName()
        }
        return source.getName() != null ? source.getName() : "";
    }
}
