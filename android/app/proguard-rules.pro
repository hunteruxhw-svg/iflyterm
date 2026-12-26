# Keep JNI native bridge class & all native method signatures intact for libtsnetbridge.so
-keep class io.qzz.ifly.agychat.tsnet.TsnetBridge {
    native <methods>;
    *;
}
-keep class io.qzz.ifly.agychat.tsnet.** { *; }

# Keep Android WebView / ViewBinding classes safely
-keepattributes *Annotation*,Signature,InnerClasses,EnclosingMethod

# OkHttp / Okio optional platform classes
-dontwarn okhttp3.**
-dontwarn okio.**
-dontwarn javax.annotation.**
-dontwarn org.conscrypt.**
-dontwarn org.bouncycastle.**
-dontwarn org.openjsse.**

# Markwon Markdown renderer
-keep class io.noties.markwon.** { *; }
-dontwarn io.noties.markwon.**
