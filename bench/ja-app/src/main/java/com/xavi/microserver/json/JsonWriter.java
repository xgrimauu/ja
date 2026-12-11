package com.xavi.microserver.json;

import java.util.Map;

public final class JsonWriter {

    private JsonWriter() {
    }

    public static String write(JsonValue value) {
        StringBuilder out = new StringBuilder();
        append(out, value);
        return out.toString();
    }

    private static void append(StringBuilder out, JsonValue value) {
        switch (value) {
            case JsonValue.JsonString string -> appendString(out, string.value());
            case JsonValue.JsonNumber number -> out.append(number.value());
            case JsonValue.JsonObject object -> appendObject(out, object.fields());
        }
    }

    private static void appendObject(StringBuilder out, Map<String, JsonValue> fields) {
        out.append('{');
        String separator = "";
        for (Map.Entry<String, JsonValue> field : fields.entrySet()) {
            out.append(separator);
            appendString(out, field.getKey());
            out.append(':');
            append(out, field.getValue());
            separator = ",";
        }
        out.append('}');
    }

    private static void appendString(StringBuilder out, String value) {
        out.append('"');
        for (char c : value.toCharArray()) {
            switch (c) {
                case '"' -> out.append("\\\"");
                case '\\' -> out.append("\\\\");
                case '\n' -> out.append("\\n");
                case '\r' -> out.append("\\r");
                case '\t' -> out.append("\\t");
                default -> {
                    if (c < 0x20) {
                        out.append(String.format("\\u%04x", (int) c));
                    } else {
                        out.append(c);
                    }
                }
            }
        }
        out.append('"');
    }
}
