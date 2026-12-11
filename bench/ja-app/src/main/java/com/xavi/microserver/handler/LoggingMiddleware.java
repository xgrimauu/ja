package com.xavi.microserver.handler;

import com.xavi.microserver.http.HttpResponse;
import com.xavi.microserver.http.Middleware;
import com.xavi.microserver.http.RouteHandler;

public final class LoggingMiddleware implements Middleware {

    @Override
    public RouteHandler wrap(RouteHandler next) {
        return request -> {
            long start = System.nanoTime();
            HttpResponse response = next.handle(request);
            long micros = (System.nanoTime() - start) / 1_000;
            System.err.printf("%s %s -> %d (%d us)%n",
                    request.method(), request.path(), response.status().code(), micros);
            return response;
        };
    }
}
