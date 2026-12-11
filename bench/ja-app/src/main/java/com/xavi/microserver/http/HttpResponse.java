package com.xavi.microserver.http;

import com.xavi.microserver.json.JsonValue;
import com.xavi.microserver.json.JsonWriter;
import com.xavi.microserver.model.ErrorResponse;
import java.util.HashMap;
import java.util.Map;

public record HttpResponse(HttpStatus status, String body, Map<String, String> headers) {

    public static final String JSON_CONTENT_TYPE = "application/json";

    public HttpResponse {
        headers = Map.copyOf(headers);
    }

    public static HttpResponse json(HttpStatus status, JsonValue body) {
        return new HttpResponse(status, JsonWriter.write(body), Map.of());
    }

    public static HttpResponse error(HttpStatus status) {
        return json(status, new ErrorResponse(status.code(), status.reason()).toJson());
    }

    public HttpResponse withHeader(String name, String value) {
        Map<String, String> merged = new HashMap<>(headers);
        merged.put(name, value);
        return new HttpResponse(status, body, merged);
    }
}
