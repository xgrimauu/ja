package com.xavi.microserver.http;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import com.xavi.microserver.config.ServerConfig;
import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

public final class MicroHttpServer {

    private final HttpServer server;
    private final RouteHandler handler;

    private MicroHttpServer(HttpServer server, RouteHandler handler) {
        this.server = server;
        this.handler = handler;
    }

    public static MicroHttpServer start(ServerConfig config, RouteHandler handler) throws IOException {
        HttpServer server = HttpServer.create(new InetSocketAddress(config.host(), config.port()), 0);
        MicroHttpServer microServer = new MicroHttpServer(server, handler);
        server.createContext("/", microServer::exchange);
        server.start();
        return microServer;
    }

    public int port() {
        return server.getAddress().getPort();
    }

    public void stop() {
        server.stop(0);
    }

    private void exchange(HttpExchange exchange) throws IOException {
        try (exchange) {
            HttpRequest request = new HttpRequest(exchange.getRequestMethod(), exchange.getRequestURI().getPath());
            HttpResponse response = respond(request);
            byte[] body = response.body().getBytes(StandardCharsets.UTF_8);
            exchange.getResponseHeaders().set("Content-Type", HttpResponse.JSON_CONTENT_TYPE);
            response.headers().forEach(exchange.getResponseHeaders()::set);
            boolean head = HttpMethod.HEAD.name().equals(request.method());
            exchange.sendResponseHeaders(response.status().code(), head ? -1 : body.length);
            if (!head) {
                try (OutputStream out = exchange.getResponseBody()) {
                    out.write(body);
                }
            }
        }
    }

    private HttpResponse respond(HttpRequest request) {
        try {
            return handler.handle(request);
        } catch (RuntimeException e) {
            e.printStackTrace(System.err);
            return HttpResponse.error(HttpStatus.INTERNAL_SERVER_ERROR);
        }
    }
}
