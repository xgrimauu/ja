package com.xavi.microserver.model;

import com.xavi.microserver.json.JsonValue;
import java.util.LinkedHashMap;
import java.util.Map;

public record ErrorResponse(int status, String error) {

    public JsonValue toJson() {
        Map<String, JsonValue> fields = new LinkedHashMap<>();
        fields.put("status", JsonValue.of(status));
        fields.put("error", JsonValue.of(error));
        return new JsonValue.JsonObject(fields);
    }
}
