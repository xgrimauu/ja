package com.xavi.microserver.service;

import com.xavi.microserver.model.AuthorProfile;

public final class AuthorService {

    private static final AuthorProfile AUTHOR = new AuthorProfile("Xavi Grimau");

    public AuthorProfile currentAuthor() {
        return AUTHOR;
    }
}
