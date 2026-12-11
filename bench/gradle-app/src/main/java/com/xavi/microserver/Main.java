package com.xavi.microserver;

import com.xavi.microserver.config.ServerConfig;
import com.xavi.microserver.handler.GetAuthorHandler;
import com.xavi.microserver.handler.HealthHandler;
import com.xavi.microserver.handler.LoggingMiddleware;
import com.xavi.microserver.http.HttpMethod;
import com.xavi.microserver.http.MicroHttpServer;
import com.xavi.microserver.http.Router;
import com.xavi.microserver.service.AuthorService;
import java.io.IOException;

public final class Main {

    private Main() {
    }

    public static void main(String[] args) throws IOException {
        ServerConfig config = ServerConfig.defaults();

        Router router = new Router()
                .route(HttpMethod.GET, "/get", new GetAuthorHandler(new AuthorService()))
                .route(HttpMethod.GET, "/health", new HealthHandler());

        MicroHttpServer server = MicroHttpServer.start(config, new LoggingMiddleware().wrap(router));
        Runtime.getRuntime().addShutdownHook(new Thread(server::stop, "shutdown"));

        System.out.println("Listening on http://" + config.host() + ":" + server.port());
        System.out.flush();
    }
}
