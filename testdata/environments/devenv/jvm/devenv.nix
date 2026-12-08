# JVM fixture (ADR-0093 D5): OpenJDK 25 and Gradle 9.9.3 and NOTHING else.
# No enterShell/enterTest/processes hooks.
{ pkgs, ... }: {
  packages = [ pkgs.jdk25 pkgs.gradle_9 ];
}
