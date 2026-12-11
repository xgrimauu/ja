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
    public void check(CompilationUnitTree unit, String filePath, Trees trees, DocTrees docTrees, List<LintDiagnostic> out) {
        SourcePositions positions = trees.getSourcePositions();
        LineMap lineMap = unit.getLineMap();
        for (ImportTree imp : unit.getImports()) {
            String qual = imp.getQualifiedIdentifier().toString();
            if (!qual.endsWith(".*")) {
                continue;
            }
            long pos = positions.getStartPosition(unit, imp);
            int line = pos >= 0 ? (int) lineMap.getLineNumber(pos) : 1;
            int col = pos >= 0 ? (int) lineMap.getColumnNumber(pos) : 1;
            out.add(new LintDiagnostic(
                    filePath,
                    line,
                    col,
                    "warning",
                    name(),
                    "wildcard import: " + qual));
        }
    }
}
