package worker;

import com.sun.source.doctree.DocCommentTree;
import com.sun.source.doctree.ReferenceTree;
import com.sun.source.tree.ClassTree;
import com.sun.source.tree.CompilationUnitTree;
import com.sun.source.tree.IdentifierTree;
import com.sun.source.tree.ImportTree;
import com.sun.source.tree.LineMap;
import com.sun.source.tree.MemberSelectTree;
import com.sun.source.tree.MethodTree;
import com.sun.source.tree.VariableTree;
import com.sun.source.util.DocTreeScanner;
import com.sun.source.util.DocTrees;
import com.sun.source.util.SourcePositions;
import com.sun.source.util.TreePath;
import com.sun.source.util.TreePathScanner;
import com.sun.source.util.Trees;

import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Set;

public final class UnusedImportRule implements LintRule {
    private record SingleImport(String qualified, String simpleName, int line, int column) {
    }

    @Override
    public String name() {
        return "unused-import";
    }

    @Override
    public void check(CompilationUnitTree unit, String filePath, Trees trees, DocTrees docTrees, List<LintDiagnostic> out) {
        SourcePositions positions = trees.getSourcePositions();
        LineMap lineMap = unit.getLineMap();

        Set<String> seen = new HashSet<>();
        List<SingleImport> candidates = new ArrayList<>();

        for (ImportTree imp : unit.getImports()) {
            String qual = imp.getQualifiedIdentifier().toString();
            if (qual.endsWith(".*")) {
                continue;
            }
            long pos = positions.getStartPosition(unit, imp);
            int line = pos >= 0 ? (int) lineMap.getLineNumber(pos) : 1;
            int col = pos >= 0 ? (int) lineMap.getColumnNumber(pos) : 1;

            String key = (imp.isStatic() ? "static:" : "") + qual;
            if (!seen.add(key)) {
                out.add(new LintDiagnostic(
                        filePath,
                        line,
                        col,
                        "warning",
                        name(),
                        "duplicate import: " + qual));
                continue;
            }
            int lastDot = qual.lastIndexOf('.');
            String simple = lastDot >= 0 ? qual.substring(lastDot + 1) : qual;
            if (!simple.isEmpty()) {
                candidates.add(new SingleImport(qual, simple, line, col));
            }
        }

        if (candidates.isEmpty()) {
            return;
        }

        Set<String> usedNames = collectUsedNames(unit, docTrees);
        for (SingleImport imp : candidates) {
            if (!usedNames.contains(imp.simpleName)) {
                out.add(new LintDiagnostic(
                        filePath,
                        imp.line,
                        imp.column,
                        "warning",
                        name(),
                        "unused import: " + imp.qualified));
            }
        }
    }

    private static Set<String> collectUsedNames(CompilationUnitTree unit, DocTrees docTrees) {
        Set<String> used = new HashSet<>();

        DocTreeScanner<Void, Void> docScanner = new DocTreeScanner<>() {
            @Override
            public Void visitReference(ReferenceTree node, Void p) {
                addJavadocIdentifiers(node.getSignature(), used);
                return super.visitReference(node, p);
            }
        };

        TreePathScanner<Void, Void> astScanner = new TreePathScanner<>() {
            @Override
            public Void visitCompilationUnit(CompilationUnitTree node, Void p) {
                scanDoc(getCurrentPath());
                scan(node.getPackageAnnotations(), p);
                scan(node.getTypeDecls(), p);
                return null;
            }

            @Override
            public Void visitClass(ClassTree node, Void p) {
                scanDoc(getCurrentPath());
                return super.visitClass(node, p);
            }

            @Override
            public Void visitMethod(MethodTree node, Void p) {
                scanDoc(getCurrentPath());
                return super.visitMethod(node, p);
            }

            @Override
            public Void visitVariable(VariableTree node, Void p) {
                scanDoc(getCurrentPath());
                return super.visitVariable(node, p);
            }

            @Override
            public Void visitIdentifier(IdentifierTree node, Void p) {
                used.add(node.getName().toString());
                return super.visitIdentifier(node, p);
            }

            @Override
            public Void visitMemberSelect(MemberSelectTree node, Void p) {
                // Only the left-hand expression can reference an imported simple name.
                return scan(node.getExpression(), p);
            }

            private void scanDoc(TreePath path) {
                if (path == null || docTrees == null) {
                    return;
                }
                DocCommentTree doc = docTrees.getDocCommentTree(path);
                if (doc != null) {
                    docScanner.scan(doc, null);
                }
            }
        };

        astScanner.scan(new TreePath(unit), null);
        return used;
    }

    private static void addJavadocIdentifiers(String sig, Set<String> used) {
        if (sig == null || sig.isEmpty()) {
            return;
        }
        int start = -1;
        for (int i = 0; i <= sig.length(); i++) {
            boolean isIdent = i < sig.length() && Character.isJavaIdentifierPart(sig.charAt(i));
            if (isIdent) {
                if (start < 0) {
                    start = i;
                }
            } else if (start >= 0) {
                used.add(sig.substring(start, i));
                start = -1;
            }
        }
    }
}
