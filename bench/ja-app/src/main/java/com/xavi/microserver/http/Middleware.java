package com.xavi.microserver.http;

@FunctionalInterface
public interface Middleware {

    RouteHandler wrap(RouteHandler next);
}
