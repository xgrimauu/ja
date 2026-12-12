package worker;

import com.sun.source.tree.CompilationUnitTree;
import com.sun.source.tree.ImportTree;
import com.sun.source.tree.LineMap;
import com.sun.source.util.DocTrees;
import com.sun.source.util.SourcePositions;
import com.sun.source.util.Trees;

import java.util.List;

public final class WildcardImportRule implements LintRule {
    @Override
    public String name() {
        return "wildcard-import";
    }

    @Override
    public void check(CompilationUnitTree compilationUnit, String filePath, Trees trees, DocTrees docTrees, List<LintDiagnostic> diagnostics) {
        SourcePositions positions = trees.getSourcePositions();
        LineMap lineMap = compilationUnit.getLineMap();
        for (ImportTree importTree : compilationUnit.getImports()) {
            String qualifiedName = importTree.getQualifiedIdentifier().toString();
            if (!qualifiedName.endsWith(".*")) {
                continue;
            }
            long startPosition = positions.getStartPosition(compilationUnit, importTree);
            int line = startPosition >= 0 ? (int) lineMap.getLineNumber(startPosition) : 1;
            int column = startPosition >= 0 ? (int) lineMap.getColumnNumber(startPosition) : 1;
            diagnostics.add(new LintDiagnostic(
                    filePath,
                    line,
                    column,
                    "warning",
                    name(),
                    "wildcard import: " + qualifiedName));
        }
    }
}
