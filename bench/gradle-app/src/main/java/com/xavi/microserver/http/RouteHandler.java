package com.xavi.microserver.http;

@FunctionalInterface
public interface RouteHandler {

    HttpResponse handle(HttpRequest request);
}
