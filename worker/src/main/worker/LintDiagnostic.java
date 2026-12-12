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
        StringBuilder stringBuilder = new StringBuilder(diagnostics.size() * 96 + 2);
        stringBuilder.append('[');
        for (int i = 0; i < diagnostics.size(); i++) {
            if (i > 0) {
                stringBuilder.append(',');
            }
            LintDiagnostic diagnostic = diagnostics.get(i);
            stringBuilder.append("{\"file\":");
            appendJsonString(stringBuilder, diagnostic.file);
            stringBuilder.append(",\"line\":").append(diagnostic.line);
            if (diagnostic.column > 0) {
                stringBuilder.append(",\"column\":").append(diagnostic.column);
            }
            stringBuilder.append(",\"severity\":");
            appendJsonString(stringBuilder, diagnostic.severity);
            stringBuilder.append(",\"rule\":");
            appendJsonString(stringBuilder, diagnostic.rule);
            stringBuilder.append(",\"message\":");
            appendJsonString(stringBuilder, diagnostic.message);
            stringBuilder.append('}');
        }
        stringBuilder.append(']');
        return stringBuilder.toString();
    }

    private static void appendJsonString(StringBuilder stringBuilder, String text) {
        if (text == null) {
            stringBuilder.append("null");
            return;
        }
        stringBuilder.append('"');
        for (int i = 0; i < text.length(); i++) {
            char character = text.charAt(i);
            switch (character) {
                case '"' -> stringBuilder.append("\\\"");
                case '\\' -> stringBuilder.append("\\\\");
                case '\b' -> stringBuilder.append("\\b");
                case '\f' -> stringBuilder.append("\\f");
                case '\n' -> stringBuilder.append("\\n");
                case '\r' -> stringBuilder.append("\\r");
                case '\t' -> stringBuilder.append("\\t");
                default -> {
                    if (character < 0x20) {
                        stringBuilder.append("\\u00");
                        stringBuilder.append(Character.forDigit((character >> 4) & 0xf, 16));
                        stringBuilder.append(Character.forDigit(character & 0xf, 16));
                    } else {
                        stringBuilder.append(character);
                    }
                }
            }
        }
        stringBuilder.append('"');
    }
}
