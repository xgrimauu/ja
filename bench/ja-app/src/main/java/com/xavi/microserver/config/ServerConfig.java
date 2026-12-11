package com.xavi.microserver.config;

public record ServerConfig(String host, int port) {

    public static final String HOST = "127.0.0.1";
    public static final int PORT = 8090;

    public ServerConfig {
        if (host == null || host.isBlank()) {
            throw new IllegalArgumentException("host must not be blank");
        }
        if (port < 0 || port > 65535) {
            throw new IllegalArgumentException("port must be between 0 and 65535: " + port);
        }
    }

    public static ServerConfig defaults() {
        String envPort = System.getenv("PORT");
        int port = (envPort != null && !envPort.isBlank()) ? Integer.parseInt(envPort.trim()) : PORT;
        return new ServerConfig(HOST, port);
    }
}
