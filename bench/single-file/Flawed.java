import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;

public class Flawed {
    public static void main(String[] args) {
        List raw = new ArrayList();
        raw.add("item");
        List<String> typed = (List<String>) raw;

        int code = args.length;
        switch (code) {
            case 0:
                System.out.println(typed);
            case 1:
                System.out.println("fell through");
                break;
        }
    }
}
