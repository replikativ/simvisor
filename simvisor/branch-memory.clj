;; Use with Ableger's dev/run.sh. The guest uses keeps.py from its test suite.
(require '[ableger.gvisor :as m] '[clojure.data.json :as json] '[clojure.java.io :as io]
         '[clojure.java.shell :as shell] '[clojure.string :as str])

(defn ask [{:keys [^java.io.OutputStream in ^java.io.InputStream out]} command]
  (.write in (.getBytes (str command "\n") "UTF-8"))
  (.flush in)
  (let [reply (future (.readLine ^java.io.BufferedReader (io/reader out)))
        line (deref reply 30000 nil)]
    (when-not (and line (re-matches #"\d+( \d+){4}" line))
      (throw (ex-info "Missing or invalid guest reply" {:command command :reply line})))
    line))

(defn verify [branch expected]
  (let [result (ask branch "sum")]
    (when-not (= expected result)
      (throw (ex-info "Branch contents differ" {:expected expected :actual result})))))

(defn restore-stats [rt live]
  (let [{:keys [exit out]} (shell/sh (:runsc rt) "--root" (str (:state rt)) "--ignore-cgroups"
                                    "events" "--stats" (:id live))]
    (when-not (zero? exit) (throw (ex-info "Cannot read sandbox events" {:exit exit})))
    (get-in (json/read-str out) ["data" "restore"])))

(defn check-stats [rt live copy shared?]
  (when (restore-stats rt live)
    (throw (ex-info "Unexpected restore counters on initial boot" {})))
  (let [stats (restore-stats rt copy)]
    (doseq [k ["loaded_bytes" "waits" "wait_ns" "views" "view_bytes" "revoked_views" "revocation_failures"]]
      (when-not (nat-int? (get stats k))
        (throw (ex-info "Missing or invalid restore counter" {:counter k}))))
    (when-not (and (zero? (stats "revocation_failures"))
                   (= shared? (pos? (stats "views")) (pos? (stats "revoked_views"))))
      (throw (ex-info "Unexpected checkpoint views" {:stats stats})))))

(defn sample [rt phase n]
  (Thread/sleep 100)
  (println phase n "live sandboxes"
           (:held (m/usage rt "trial")) "bytes held"
           (str/trim (slurp (io/file (System/getenv "CGROUP") "memory.current"))) "bytes charged"))

(defn image [rt machine name]
  (io/file (:machines rt) (:id machine) "image" name))

(defn image-size [rt machine]
  (.length (image rt machine "pages.img")))

(defn check-increment [rt parent snapshot]
  (let [size (image-size rt snapshot)]
    (when-not (and (< 0 size (image-size rt parent))
                   (java.nio.file.Files/isSameFile
                    (.toPath (image rt parent "pages.img"))
                    (.toPath (image rt snapshot "base_0.img"))))
      (throw (ex-info "Expected incremental pages" {:size size})))
    (println "child image bytes" size)))

(defn verify-restore [rt machine expected]
  (let [copy (m/continue-live! rt machine)]
    (try (verify copy expected) (finally (m/end! rt copy)))))

(defn trial [rt guest mounts shared?]
  (let [live (m/start-live! rt {:rootfs "/" :command ["python3" guest]
                                :account "trial" :reseed :same
                                :env {"MB" 64 "PYTHONDONTWRITEBYTECODE" 1}
                                :mounts mounts})
        copies (atom [])]
    (try
      (let [initial (ask live "sum")
            root (m/freeze-live! rt live)]
        (println "base image bytes" (image-size rt root))
        (sample rt "root" 1)
        (dotimes [i 4]
          (let [branch (m/continue-live! rt root)]
            (swap! copies conj branch)
            (verify branch initial)
            (sample rt "read" (+ 2 i))))
        (let [siblings @copies
              changed (mapv (fn [branch seed]
                              (verify branch initial)
                              (ask branch (str "change " seed)))
                            siblings (range 1 5))]
          (when-not (= 5 (count (set (conj changed initial))))
            (throw (ex-info "Expected distinct branches" {})))
          (verify live initial)
          (sample rt "written" 5)
          (check-stats rt live (first siblings) shared?)
          (doseq [[branch expected] (map vector siblings changed)]
            (verify branch expected)
            (let [snapshot (m/freeze-live! rt branch)]
              (check-increment rt root snapshot)
              (verify-restore rt snapshot expected)))
          (verify-restore rt root initial)
          (verify live initial)
          (println "branch checks passed")))
      (finally
        (doseq [copy @copies] (m/end! rt copy))
        (m/end! rt live)))))

(let [rt (m/open-runtime {:runsc (System/getenv "RUNSC") :store "/tmp/branches"
                          :cgroup (System/getenv "CGROUP") :incremental? true
                          :flags ["--ignore-cgroups" "--platform=systrap"]})]
  (try
    (trial rt "/test/keeps.py" {(str (System/getProperty "user.dir") "/test/ableger") "/test"} false)
    (when (System/getenv "CHECK_SHARED_VIEWS")
      (trial (update rt :flags conj "--experimental-shared-checkpoint-views=adaptive")
             "/simvisor/shared-memory.py" {"/simvisor" "/simvisor"} true))
    (finally (m/close-runtime! rt) (shutdown-agents))))
