package com.xavi.microserver.http;

import java.util.Arrays;
import java.util.Optional;

public enum HttpMethod {
    GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS;

    public static Optional<HttpMethod> from(String name) {
        return Arrays.stream(values())
                .filter(method -> method.name().equals(name))
                .findFirst();
    }
}
