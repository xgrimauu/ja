package worker;

import com.sun.source.tree.CompilationUnitTree;
import com.sun.source.util.DocTrees;
import com.sun.source.util.Trees;

import java.util.List;

public interface LintRule {
    String name();

    void check(CompilationUnitTree compilationUnit, String filePath, Trees trees, DocTrees docTrees, List<LintDiagnostic> diagnostics);
}
