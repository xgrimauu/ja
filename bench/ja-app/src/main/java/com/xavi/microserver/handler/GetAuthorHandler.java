package com.xavi.microserver.handler;

import com.xavi.microserver.http.HttpRequest;
import com.xavi.microserver.http.HttpResponse;
import com.xavi.microserver.http.HttpStatus;
import com.xavi.microserver.http.RouteHandler;
import com.xavi.microserver.service.AuthorService;

public final class GetAuthorHandler implements RouteHandler {

    private final AuthorService authorService;

    public GetAuthorHandler(AuthorService authorService) {
        this.authorService = authorService;
    }

    @Override
    public HttpResponse handle(HttpRequest request) {
        return HttpResponse.json(HttpStatus.OK, authorService.currentAuthor().toJson());
    }
}
