package com.xavi.microserver.model;

import com.xavi.microserver.json.JsonValue;

public record AuthorProfile(String author) {

    public JsonValue toJson() {
        return JsonValue.object("author", JsonValue.of(author));
    }
}
