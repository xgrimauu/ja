package com.xavi.microserver.http;

import java.util.EnumMap;
import java.util.HashMap;
import java.util.Map;
import java.util.Optional;
import java.util.stream.Collectors;

public final class Router implements RouteHandler {

    private final Map<String, Map<HttpMethod, RouteHandler>> routes = new HashMap<>();

    public Router route(HttpMethod method, String path, RouteHandler handler) {
        routes.computeIfAbsent(path, key -> new EnumMap<>(HttpMethod.class)).put(method, handler);
        return this;
    }

    @Override
    public HttpResponse handle(HttpRequest request) {
        Map<HttpMethod, RouteHandler> handlers = routes.get(request.path());
        if (handlers == null) {
            return HttpResponse.error(HttpStatus.NOT_FOUND);
        }
        Optional<RouteHandler> handler = HttpMethod.from(request.method()).map(handlers::get);
        if (handler.isEmpty()) {
            String allowed = handlers.keySet().stream().map(Enum::name).collect(Collectors.joining(", "));
            return HttpResponse.error(HttpStatus.METHOD_NOT_ALLOWED).withHeader("Allow", allowed);
        }
        return handler.get().handle(request);
    }
}
