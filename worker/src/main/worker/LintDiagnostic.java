package worker;

import java.util.List;

public record LintDiagnostic(
        String file,
        int line,
        int column,
        String severity,
        String rule,
        String message) {

    public static String toJsonArray(List<LintDiagnostic> diagnostics) {
        StringBuilder sb = new StringBuilder(diagnostics.size() * 96 + 2);
        sb.append('[');
        for (int i = 0; i < diagnostics.size(); i++) {
            if (i > 0) {
                sb.append(',');
            }
            LintDiagnostic d = diagnostics.get(i);
            sb.append("{\"file\":");
            appendJsonString(sb, d.file);
            sb.append(",\"line\":").append(d.line);
            if (d.column > 0) {
                sb.append(",\"column\":").append(d.column);
            }
            sb.append(",\"severity\":");
            appendJsonString(sb, d.severity);
            sb.append(",\"rule\":");
            appendJsonString(sb, d.rule);
            sb.append(",\"message\":");
            appendJsonString(sb, d.message);
            sb.append('}');
        }
        sb.append(']');
        return sb.toString();
    }

    private static void appendJsonString(StringBuilder sb, String s) {
        if (s == null) {
            sb.append("null");
            return;
        }
        sb.append('"');
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            switch (c) {
                case '"' -> sb.append("\\\"");
                case '\\' -> sb.append("\\\\");
                case '\b' -> sb.append("\\b");
                case '\f' -> sb.append("\\f");
                case '\n' -> sb.append("\\n");
                case '\r' -> sb.append("\\r");
                case '\t' -> sb.append("\\t");
                default -> {
                    if (c < 0x20) {
                        sb.append("\\u00");
                        sb.append(Character.forDigit((c >> 4) & 0xf, 16));
                        sb.append(Character.forDigit(c & 0xf, 16));
                    } else {
                        sb.append(c);
                    }
                }
            }
        }
        sb.append('"');
    }
}
