package com.xavi.microserver.json;

import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;

public sealed interface JsonValue {

    record JsonString(String value) implements JsonValue {
    }

    record JsonNumber(long value) implements JsonValue {
    }

    record JsonObject(Map<String, JsonValue> fields) implements JsonValue {

        public JsonObject {
            fields = Collections.unmodifiableMap(new LinkedHashMap<>(fields));
        }
    }

    static JsonValue of(String value) {
        return new JsonString(value);
    }

    static JsonValue of(long value) {
        return new JsonNumber(value);
    }

    static JsonValue object(String key, JsonValue value) {
        return new JsonObject(Map.of(key, value));
    }
}
