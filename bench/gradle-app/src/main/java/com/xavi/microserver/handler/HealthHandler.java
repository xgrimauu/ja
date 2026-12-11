package com.xavi.microserver.handler;

import com.xavi.microserver.http.HttpRequest;
import com.xavi.microserver.http.HttpResponse;
import com.xavi.microserver.http.HttpStatus;
import com.xavi.microserver.http.RouteHandler;
import com.xavi.microserver.json.JsonValue;

public final class HealthHandler implements RouteHandler {

    private static final JsonValue HEALTHY = JsonValue.object("status", JsonValue.of("ok"));

    @Override
    public HttpResponse handle(HttpRequest request) {
        return HttpResponse.json(HttpStatus.OK, HEALTHY);
    }
}
