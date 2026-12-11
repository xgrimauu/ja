public class Hello {
    public static void main(String[] args) {
        if (args.length == 0) {
            System.out.println("Hello from ja!");
            return;
        }
        System.out.println("Hello, " + String.join(" ", args) + "!");
    }
}
