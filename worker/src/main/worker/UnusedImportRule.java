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
    public void check(CompilationUnitTree compilationUnit, String filePath, Trees trees, DocTrees docTrees, List<LintDiagnostic> diagnostics) {
        SourcePositions positions = trees.getSourcePositions();
        LineMap lineMap = compilationUnit.getLineMap();

        Set<String> seenImports = new HashSet<>();
        List<SingleImport> candidates = new ArrayList<>();

        for (ImportTree importTree : compilationUnit.getImports()) {
            String qualifiedName = importTree.getQualifiedIdentifier().toString();
            if (qualifiedName.endsWith(".*")) {
                continue;
            }
            long startPosition = positions.getStartPosition(compilationUnit, importTree);
            int line = startPosition >= 0 ? (int) lineMap.getLineNumber(startPosition) : 1;
            int column = startPosition >= 0 ? (int) lineMap.getColumnNumber(startPosition) : 1;

            String importKey = (importTree.isStatic() ? "static:" : "") + qualifiedName;
            if (!seenImports.add(importKey)) {
                diagnostics.add(new LintDiagnostic(
                        filePath,
                        line,
                        column,
                        "warning",
                        name(),
                        "duplicate import: " + qualifiedName));
                continue;
            }
            int lastDotIndex = qualifiedName.lastIndexOf('.');
            String simpleName = lastDotIndex >= 0 ? qualifiedName.substring(lastDotIndex + 1) : qualifiedName;
            if (!simpleName.isEmpty()) {
                candidates.add(new SingleImport(qualifiedName, simpleName, line, column));
            }
        }

        if (candidates.isEmpty()) {
            return;
        }

        Set<String> usedNames = collectUsedNames(compilationUnit, docTrees);
        for (SingleImport singleImport : candidates) {
            if (!usedNames.contains(singleImport.simpleName)) {
                diagnostics.add(new LintDiagnostic(
                        filePath,
                        singleImport.line,
                        singleImport.column,
                        "warning",
                        name(),
                        "unused import: " + singleImport.qualified));
            }
        }
    }

    private static Set<String> collectUsedNames(CompilationUnitTree compilationUnit, DocTrees docTrees) {
        Set<String> usedNames = new HashSet<>();

        DocTreeScanner<Void, Void> docScanner = new DocTreeScanner<>() {
            @Override
            public Void visitReference(ReferenceTree node, Void unused) {
                addJavadocIdentifiers(node.getSignature(), usedNames);
                return super.visitReference(node, unused);
            }
        };

        TreePathScanner<Void, Void> astScanner = new TreePathScanner<>() {
            @Override
            public Void visitCompilationUnit(CompilationUnitTree node, Void unused) {
                scanDoc(getCurrentPath());
                scan(node.getPackageAnnotations(), unused);
                scan(node.getTypeDecls(), unused);
                return null;
            }

            @Override
            public Void visitClass(ClassTree node, Void unused) {
                scanDoc(getCurrentPath());
                return super.visitClass(node, unused);
            }

            @Override
            public Void visitMethod(MethodTree node, Void unused) {
                scanDoc(getCurrentPath());
                return super.visitMethod(node, unused);
            }

            @Override
            public Void visitVariable(VariableTree node, Void unused) {
                scanDoc(getCurrentPath());
                return super.visitVariable(node, unused);
            }

            @Override
            public Void visitIdentifier(IdentifierTree node, Void unused) {
                usedNames.add(node.getName().toString());
                return super.visitIdentifier(node, unused);
            }

            @Override
            public Void visitMemberSelect(MemberSelectTree node, Void unused) {
                // Only the left-hand expression can reference an imported simple name.
                return scan(node.getExpression(), unused);
            }

            private void scanDoc(TreePath path) {
                if (path == null || docTrees == null) {
                    return;
                }
                DocCommentTree docComment = docTrees.getDocCommentTree(path);
                if (docComment != null) {
                    docScanner.scan(docComment, null);
                }
            }
        };

        astScanner.scan(new TreePath(compilationUnit), null);
        return usedNames;
    }

    private static void addJavadocIdentifiers(String signature, Set<String> usedNames) {
        if (signature == null || signature.isEmpty()) {
            return;
        }
        int identifierStart = -1;
        for (int i = 0; i <= signature.length(); i++) {
            boolean isIdentifierChar = i < signature.length() && Character.isJavaIdentifierPart(signature.charAt(i));
            if (isIdentifierChar) {
                if (identifierStart < 0) {
                    identifierStart = i;
                }
            } else if (identifierStart >= 0) {
                usedNames.add(signature.substring(identifierStart, i));
                identifierStart = -1;
            }
        }
    }
}
