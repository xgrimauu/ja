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
        List<LintDiagnostic> diagnostics = new ArrayList<>();
        boolean compileError = false;

        try (StandardJavaFileManager fileManager = compiler.getStandardFileManager(collector, Locale.ROOT, StandardCharsets.UTF_8)) {
            Iterable<? extends JavaFileObject> fileObjects = fileManager.getJavaFileObjectsFromStrings(files);
            JavaCompiler.CompilationTask rawTask = compiler.getTask(null, fileManager, collector, options, null, fileObjects);
            JavacTask task = (JavacTask) rawTask;

            Iterable<? extends CompilationUnitTree> parsedUnits = task.parse();
            boolean hasParseErrors = hasErrors(collector);
            if (!hasParseErrors) {
                task.analyze();
            }

            compileError = hasErrors(collector);
            for (Diagnostic<? extends JavaFileObject> javacDiagnostic : collector.getDiagnostics()) {
                LintDiagnostic converted = convertDiagnostic(javacDiagnostic);
                if (converted != null) {
                    diagnostics.add(converted);
                }
            }

            if (!hasParseErrors && !enabledRules.isEmpty()) {
                List<LintRule> activeRules = selectRules(enabledRules);
                if (!activeRules.isEmpty()) {
                    Trees trees = Trees.instance(task);
                    DocTrees docTrees = DocTrees.instance(task);
                    for (CompilationUnitTree compilationUnit : parsedUnits) {
                        String filePath = resolveSourcePath(compilationUnit.getSourceFile());
                        for (LintRule rule : activeRules) {
                            rule.check(compilationUnit, filePath, trees, docTrees, diagnostics);
                        }
                    }
                }
            }
        } catch (IOException | RuntimeException exception) {
            compileError = true;
            String message = exception.getMessage() != null && !exception.getMessage().isBlank() ? exception.getMessage() : exception.toString();
            diagnostics.add(new LintDiagnostic("", 0, 0, "error", "compile", message));
        }

        return new Result(!compileError, diagnostics);
    }

    private static List<LintRule> selectRules(List<String> enabledNames) {
        Set<String> enabledSet = new HashSet<>(enabledNames);
        List<LintRule> selectedRules = new ArrayList<>();
        for (LintRule rule : ALL_RULES) {
            if (enabledSet.contains(rule.name())) {
                selectedRules.add(rule);
            }
        }
        return selectedRules;
    }

    private static boolean hasErrors(DiagnosticCollector<JavaFileObject> collector) {
        for (Diagnostic<? extends JavaFileObject> diagnostic : collector.getDiagnostics()) {
            if (diagnostic.getKind() == Diagnostic.Kind.ERROR) {
                return true;
            }
        }
        return false;
    }

    private static LintDiagnostic convertDiagnostic(Diagnostic<? extends JavaFileObject> diagnostic) {
        String severity;
        if (diagnostic.getKind() == Diagnostic.Kind.ERROR) {
            severity = "error";
        } else if (diagnostic.getKind() == Diagnostic.Kind.WARNING || diagnostic.getKind() == Diagnostic.Kind.MANDATORY_WARNING) {
            severity = "warning";
        } else {
            return null;
        }

        String filePath = resolveSourcePath(diagnostic.getSource());
        int line = diagnostic.getLineNumber() > 0 ? (int) diagnostic.getLineNumber() : 0;
        int column = diagnostic.getColumnNumber() > 0 ? (int) diagnostic.getColumnNumber() : 0;

        String rawMessage = diagnostic.getMessage(Locale.ROOT);
        if (rawMessage == null) {
            rawMessage = "";
        }
        int newlineIndex = rawMessage.indexOf('\n');
        String firstLine = (newlineIndex >= 0 ? rawMessage.substring(0, newlineIndex) : rawMessage).trim();

        String rule;
        if ("error".equals(severity)) {
            rule = "compile";
        } else {
            rule = extractWarningCategory(diagnostic.toString(), firstLine);
        }

        String bracketPrefix = "[" + rule + "] ";
        if (firstLine.startsWith(bracketPrefix)) {
            firstLine = firstLine.substring(bracketPrefix.length()).trim();
        }

        return new LintDiagnostic(filePath, line, column, severity, rule, firstLine);
    }

    private static String extractWarningCategory(String formatted, String messageFirstLine) {
        String fromMessage = parseBracketRule(messageFirstLine);
        if (fromMessage != null) {
            return fromMessage;
        }
        if (formatted != null) {
            int warningIndex = formatted.indexOf("warning:");
            if (warningIndex >= 0) {
                String remaining = formatted.substring(warningIndex + "warning:".length()).trim();
                String fromFormatted = parseBracketRule(remaining);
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
        int closeBracketIndex = text.indexOf(']');
        if (closeBracketIndex <= 1) {
            return null;
        }
        String candidate = text.substring(1, closeBracketIndex).trim();
        for (int i = 0; i < candidate.length(); i++) {
            char character = candidate.charAt(i);
            if (!Character.isLetterOrDigit(character) && character != '-' && character != '_') {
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
